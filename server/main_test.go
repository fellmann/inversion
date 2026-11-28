package main

// Tests ohne Netz: künstliche GRIB2-Dateien von einem lokalen Ersatz-DWD.

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"sync"
	"testing"
	"time"
)

const testNI, testNJ = 40, 40

// gribFile baut ein GRIB2 mit vollständiger Bitmap; bits = 0 ergibt ein konstantes Feld mit Wert ref.
func gribFile(ref float32, bits int, raw uint16) []byte {
	section := func(nr byte, size int) []byte {
		s := make([]byte, size)
		binary.BigEndian.PutUint32(s, uint32(size))
		s[4] = nr
		return s
	}
	n := testNI * testNJ
	g := section(3, 72)
	put := func(off int, v float64) { binary.BigEndian.PutUint32(g[off:], uint32(int64(math.Round(v)))) }
	put(30, testNI)
	put(34, testNJ)
	put(46, 47.6e6)
	put(50, 7.46e6)
	put(55, 47.6e6+(testNJ-1)*0.02e6)
	put(59, 7.46e6+(testNI-1)*0.02e6)
	g[71] = 64
	s5 := section(5, 21)
	binary.BigEndian.PutUint32(s5[5:], uint32(n))
	binary.BigEndian.PutUint32(s5[11:], math.Float32bits(ref))
	s5[19] = byte(bits)
	s6 := section(6, 6+n/8)
	for i := 6; i < len(s6); i++ {
		s6[i] = 0xff
	}
	s7 := section(7, 5+n*bits/8)
	if bits == 16 {
		for i := range n {
			binary.BigEndian.PutUint16(s7[5+2*i:], raw)
		}
	}
	return bytes.Join([][]byte{make([]byte, 16), g, s5, s6, s7, []byte("7777")}, nil)
}

func TestPacking(t *testing.T) {
	// 12 Bit: Werte 0xABC und 0x123
	p := Packing{Bits: 12}
	data := []byte{0xab, 0xc1, 0x23}
	if a, b := p.Value(data, 0), p.Value(data, 1); a != 0xabc || b != 0x123 {
		t.Fatalf("12 Bit: %v %v", a, b)
	}
	// konstantes Feld (z. B. wolkenfreie Schicht)
	f, err := parseGrib(gribFile(100, 0, 0))
	if err != nil {
		t.Fatal(err)
	}
	if b := f.PercentBytes(); len(b) != testNI*testNJ || b[0] != 100 || b[len(b)-1] != 100 {
		t.Fatalf("konstantes Feld: %d Werte", len(b))
	}
	if _, err := parseGrib(gribFile(0, 16, 1)[:200]); err == nil {
		t.Fatal("abgeschnittene Datei ohne Fehler")
	}
}

func TestBunzip2(t *testing.T) {
	if _, err := exec.LookPath("bzip2"); err != nil {
		t.Skip("bzip2 fehlt")
	}
	// größer als der Startpuffer, damit auch das Vergrößern geprüft wird
	want := make([]byte, 5<<20)
	for i := range want {
		want[i] = byte(i * i >> 7)
	}
	cmd := exec.Command("bzip2", "-c")
	cmd.Stdin = bytes.NewReader(want)
	packed, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	got, err := bunzip2(packed)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("%d Bytes, %v", len(got), err)
	}
	for _, bad := range [][]byte{nil, []byte("kein bzip2"), packed[:len(packed)/2]} {
		if _, err := bunzip2(bad); err == nil {
			t.Fatalf("defekte Daten (%d Bytes) ohne Fehler", len(bad))
		}
	}
}

func TestNeededSteps(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		run, now string
		want     int
	}{
		{"2026112803", "2026-11-28T07:00:00Z", 35}, // bis morgen 15 Uhr MEZ
		{"2026112818", "2026-11-28T22:00:00Z", 31}, // abends: 24 h + 3 h Reserve
		{"2026112821", "2026-11-28T23:30:00Z", 41}, // nach Mitternacht: "morgen" ist der übernächste Tag
		{"2026112818", "2026-11-28T23:00:00Z", 44}, // Mitternacht mit älterem Lauf
		{"2026062803", "2026-06-28T07:00:00Z", 34}, // Sommerzeit
		{"2026112600", "2026-11-28T07:00:00Z", 48}, // begrenzt auf die Modelllänge
	} {
		now, _ := time.Parse(time.RFC3339, c.now)
		if got, _ := neededSteps(c.run, now, loc); got != c.want {
			t.Errorf("Lauf %s, jetzt %s: %d statt %d", c.run, c.now, got, c.want)
		}
	}
}

func TestBuildExtendAndServe(t *testing.T) {
	if _, err := exec.LookPath("bzip2"); err != nil {
		t.Skip("bzip2 fehlt")
	}
	pack := func(b []byte) []byte {
		cmd := exec.Command("bzip2", "-c")
		cmd.Stdin = bytes.NewReader(b)
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	hhlName := regexp.MustCompile(`_(\d+)_hhl\.grib2`)
	clcName := regexp.MustCompile(`_(\d{3})_(\d+)_clc\.grib2`)
	var mu sync.Mutex
	gets := 0
	cache := map[string][]byte{}
	dwd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		gets++
		var key string
		var grib func() []byte
		if m := hhlName.FindStringSubmatch(r.URL.Path); m != nil {
			k, _ := strconv.Atoi(m[1])
			key, grib = "hhl"+m[1], func() []byte { return gribFile(float32((66-k)*300), 0, 0) }
		} else if m := clcName.FindStringSubmatch(r.URL.Path); m != nil && m[2] == "60" {
			key, grib = "full", func() []byte { return gribFile(100, 0, 0) } // konstant 100 %
		} else if m != nil {
			key, grib = "half", func() []byte { return gribFile(0, 16, 50) } // 50 %
		} else {
			key, grib = "2d", func() []byte { return gribFile(280, 16, 0) }
		}
		if cache[key] == nil {
			cache[key] = pack(grib())
		}
		w.Write(cache[key])
	}))
	defer dwd.Close()

	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.CacheDir, cfg.DWDBase = t.TempDir(), dwd.URL
	srv := newServer(cfg)
	ctx := context.Background()

	if err := srv.upd.build(ctx, "2026112800", 24); err != nil {
		t.Fatal(err)
	}
	meta := latestMeta(cfg.CacheDir)
	perStep := len(meta.KS) + len(surfaceVars)
	if want := 66 + 25*perStep; gets != want {
		t.Fatalf("erster Build: %d Downloads statt %d", gets, want)
	}
	first, name, err := srv.location(cfg.DefaultPlace)
	if err != nil {
		t.Fatal(err)
	}

	// Verlängerung lädt nur die fehlenden Stunden und ersetzt die Ortsdatei
	gets = 0
	if err := srv.upd.build(ctx, "2026112800", 30); err != nil {
		t.Fatal(err)
	}
	if gets != 6*perStep {
		t.Fatalf("Verlängerung: %d Downloads statt %d", gets, 6*perStep)
	}
	if _, err := os.Stat(filepath.Join(cfg.CacheDir, "loc", name)); err == nil {
		t.Fatal("alte Ortsdatei nicht gelöscht")
	}
	second, _, err := srv.location(cfg.DefaultPlace)
	if err != nil {
		t.Fatal(err)
	}
	var a, b Cloud3D
	json.Unmarshal(first, &a)
	json.Unmarshal(second, &b)
	if len(a.Times) != 25 || len(b.Times) != 31 || len(b.CLC) != 31 || len(b.Surface.T2m) != 31 {
		t.Fatalf("Zeitschritte: %d, %d", len(a.Times), len(b.Times))
	}
	values := map[int]bool{}
	for _, v := range b.CLC[30] {
		values[v] = true
	}
	if !values[100] || !values[50] || len(values) != 2 || b.Surface.T2m[30][0] != 6.9 {
		t.Fatalf("Werte: %v, t2m %v", values, b.Surface.T2m[30][0])
	}
	// kürzerer Bedarf ändert nichts; neuer Lauf löscht den alten
	gets = 0
	if err := srv.upd.build(ctx, "2026112800", 26); err != nil || gets != 0 {
		t.Fatalf("unnötige Downloads: %d %v", gets, err)
	}
	if err := srv.upd.build(ctx, "2026112803", 24); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(cfg.CacheDir, "run_2026112800")); err == nil {
		t.Fatal("alter Lauf nicht gelöscht")
	}
	if _, _, err := srv.location(Place{40, -20}); err == nil {
		t.Fatal("Ort außerhalb ohne Fehler")
	}
}
