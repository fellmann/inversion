package main

import (
	"bytes"
	"compress/flate"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"
)

// Berechnet aus dem zwischengespeicherten ICON-D2-Lauf das 3D-Wolken-Zwischenformat für einen Ort.

var errOutOfDomain = errors.New("außerhalb des Modellgebiets")

type outOfDomain string

func (e outOfDomain) Error() string   { return string(e) }
func (e outOfDomain) Is(t error) bool { return t == errOutOfDomain }

type Place struct {
	Lat float64 `json:"lat"`
	Lon float64 `json:"lon"`
}

// toLatLon: lokale Näherung, Meter (Ost x, Nord y) relativ zum Mittelpunkt -> Lat/Lon
func (p Place) toLatLon(x, y float64) (float64, float64) {
	return p.Lat + y/111132.0, p.Lon + x/(111320.0*math.Cos(p.Lat*math.Pi/180))
}

type Surface struct {
	T2m    [][]float64 `json:"t2m"`
	Precip [][]float64 `json:"precip"`
	Snow   [][]int     `json:"snow"`
}

// Cloud3D ist das Zwischenformat "cloud3d/1" (Beschreibung in der README).
type Cloud3D struct {
	Format    string   `json:"format"`
	Model     string   `json:"model"`
	Source    string   `json:"source"`
	Run       string   `json:"run"`
	Generated string   `json:"generated"`
	Center    Place    `json:"center"`
	HalfSize  int      `json:"half_size"`
	Cell      int      `json:"cell"`
	NX        int      `json:"nx"`
	NY        int      `json:"ny"`
	NZ        int      `json:"nz"`
	Times     []string `json:"times"`
	Heights   []int    `json:"heights"`
	CLC       [][]int  `json:"clc"`
	Surface   *Surface `json:"surface,omitempty"`
}

// window: Ausschnitt des Modellgitters um das Gebiet.
type window struct {
	lat0, lon0, dlat, dlon float64
	nx, ny                 int
	idx                    []int // Index jedes Fensterpunkts im gepackten Feld (zeilenweise)
	last                   int   // größter benötigter Index
}

func (w *window) pick(f func(p int) float64) []float64 {
	out := make([]float64, len(w.idx))
	for i, p := range w.idx {
		out[i] = f(p)
	}
	return out
}

// sample: bilinear aus Fensterwerten an Lat/Lon.
func (w *window) sample(v []float64, lat, lon float64) float64 {
	fy := (lat - w.lat0) / w.dlat
	fx := math.Mod(lon-w.lon0+720, 360) / w.dlon
	y0 := max(0, min(w.ny-2, int(math.Floor(fy))))
	x0 := max(0, min(w.nx-2, int(math.Floor(fx))))
	ay := math.Max(0, math.Min(1, fy-float64(y0)))
	ax := math.Max(0, math.Min(1, fx-float64(x0)))
	o := y0*w.nx + x0
	return v[o]*(1-ax)*(1-ay) + v[o+1]*ax*(1-ay) + v[o+w.nx]*(1-ax)*ay + v[o+w.nx+1]*ax*ay
}

func newWindow(cfg Config, c Place, g Grid, bitmap []byte) (*window, error) {
	hs := float64(cfg.HalfSize)
	latS, lonW := c.toLatLon(-hs, -hs)
	latN, lonE := c.toLatLon(hs, hs)
	rel := func(lon float64) float64 { return math.Mod(lon-g.Lon0+720, 360) }
	// +1 Zelle Rand für die Interpolation
	j0 := int(math.Floor((latS-g.Lat0)/g.DLat)) - 1
	j1 := int(math.Ceil((latN-g.Lat0)/g.DLat)) + 1
	i0 := int(math.Floor(rel(lonW)/g.DLon)) - 1
	i1 := int(math.Ceil(rel(lonE)/g.DLon)) + 1
	if j0 < 0 || j1 >= g.NJ || i0 < 0 || i1 >= g.NI || i1 <= i0 {
		return nil, outOfDomain("Der Ort liegt außerhalb des ICON-D2-Modellgebiets (Deutschland und Umgebung).")
	}
	w := &window{lat0: g.Lat0 + float64(j0)*g.DLat, lon0: math.Mod(g.Lon0+float64(i0)*g.DLon, 360),
		dlat: g.DLat, dlon: g.DLon, nx: i1 - i0 + 1, ny: j1 - j0 + 1}
	for j := j0; j <= j1; j++ {
		k := rank(bitmap, j*g.NI+i0)
		for i := i0; i <= i1; i++ {
			if !isSet(bitmap, j*g.NI+i) {
				return nil, outOfDomain("Der Ort liegt am Rand oder außerhalb des ICON-D2-Modellgebiets.")
			}
			w.idx = append(w.idx, k)
			w.last = max(w.last, k)
			k++
		}
	}
	return w, nil
}

// readLayer entpackt eine clc-Schicht nur so weit, wie das Fenster reicht.
func readLayer(f string, w *window) ([]float64, error) {
	b, err := os.ReadFile(f)
	if err != nil {
		return nil, err
	}
	buf := make([]byte, w.last+1)
	if _, err := io.ReadFull(flate.NewReader(bytes.NewReader(b)), buf); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Base(f), err)
	}
	return w.pick(func(p int) float64 { return float64(buf[p]) }), nil
}

// readSurface: Fensterwerte eines 2D-Felds (Kopfzeile [R,E,D,bits] + gepackte Rohdaten).
func readSurface(f string, w *window) ([]float64, error) {
	b, err := readDeflate(f)
	if err != nil {
		return nil, err
	}
	hdr, data, ok := bytes.Cut(b, []byte("\n"))
	var h []float64
	if !ok || json.Unmarshal(hdr, &h) != nil || len(h) != 4 {
		return nil, fmt.Errorf("%s: ungültige Datei", filepath.Base(f))
	}
	p := Packing{R: h[0], E: int(h[1]), D: int(h[2]), Bits: int(h[3])}
	if len(data)*8 < (w.last+1)*p.Bits {
		return nil, fmt.Errorf("%s: Datei zu kurz", filepath.Base(f))
	}
	return w.pick(func(i int) float64 { return p.Value(data, i) }), nil
}

// parallel führt f(0..n-1) auf allen Kernen aus und liefert den ersten Fehler.
func parallel(n int, f func(i int) error) error {
	var wg sync.WaitGroup
	errs := make([]error, n)
	sem := make(chan struct{}, runtime.GOMAXPROCS(0))
	for i := range n {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() {
				if r := recover(); r != nil {
					errs[i] = fmt.Errorf("%v", r)
				}
				<-sem
				wg.Done()
			}()
			errs[i] = f(i)
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

func round(v float64, digits int) float64 {
	m := math.Pow10(digits)
	return math.Round(v*m) / m
}

func buildLocation(cfg Config, meta *RunMeta, c Place) (*Cloud3D, error) {
	dir := cfg.CacheDir
	var gm GridMeta
	var hm HHLMeta
	if err := readJSON(filepath.Join(dir, "grid.json"), &gm); err != nil {
		return nil, err
	}
	if err := readJSON(filepath.Join(dir, "hhl", "meta.json"), &hm); err != nil {
		return nil, err
	}
	bitmap, err := os.ReadFile(filepath.Join(dir, "bitmap.bin"))
	if err != nil {
		return nil, err
	}
	w, err := newWindow(cfg, c, gm.Grid, bitmap)
	if err != nil {
		return nil, err
	}

	// Halbflächenhöhen im Fenster
	var hl [67][]float64
	for k := 1; k <= 66; k++ {
		lm, ok := hm.Levels[k]
		if !ok {
			return nil, fmt.Errorf("hhl: Level %d fehlt", k)
		}
		p := lm.packing()
		var data []byte
		if p.Bits != 0 {
			if data, err = readDeflate(filepath.Join(dir, "hhl", fmt.Sprintf("L%d.gz", k))); err != nil {
				return nil, err
			}
		}
		hl[k] = w.pick(func(i int) float64 { return p.Value(data, i) })
	}

	// Schichten: von unten nach oben, soweit im Fenster unterhalb MaxHeight
	var ks []int
	for _, k := range meta.KS {
		low := math.Inf(1)
		for _, v := range hl[k+1] {
			low = math.Min(low, v)
		}
		if low < cfg.MaxHeight {
			ks = append(ks, k)
		}
	}

	// Zielgitter (Zellmitten)
	hs := cfg.HalfSize
	n := 2 * hs / cfg.Cell
	cols := make([][2]float64, 0, n*n)
	for j := range n {
		for i := range n {
			lat, lon := c.toLatLon(float64(-hs)+(float64(i)+0.5)*float64(cfg.Cell), float64(-hs)+(float64(j)+0.5)*float64(cfg.Cell))
			cols = append(cols, [2]float64{lat, lon})
		}
	}
	t0, err := time.Parse("2006010215", meta.Run)
	if err != nil {
		return nil, err
	}
	const iso = "2006-01-02T15:04:05Z"
	out := &Cloud3D{
		Format: "cloud3d/1", Model: "ICON-D2",
		Source: "DWD Open Data, Variable clc (Wolkenbedeckungsgrad je Modellschicht, %)",
		Run:    t0.Format(iso), Generated: time.Now().UTC().Format(iso),
		Center: c, HalfSize: hs, Cell: cfg.Cell, NX: n, NY: n, NZ: len(ks),
		Times:   make([]string, meta.Steps+1),
		CLC:     make([][]int, meta.Steps+1),
		Heights: make([]int, 0, (len(ks)+1)*n*n),
	}
	// heights: (nz+1) Halbflächen von unten nach oben, je ny*nx; 66 = Boden, dann Oberkante der Schichten
	for _, hk := range append([]int{66}, ks...) {
		for _, p := range cols {
			out.Heights = append(out.Heights, int(math.Round(w.sample(hl[hk], p[0], p[1]))))
		}
	}

	err = parallel(meta.Steps+1, func(t int) error {
		out.Times[t] = t0.Add(time.Duration(t) * time.Hour).Format(iso)
		flat := make([]int, 0, len(ks)*len(cols))
		for _, k := range ks {
			v, err := readLayer(layerFile(dir, meta.Run, t, k), w)
			if err != nil {
				return err
			}
			for _, p := range cols {
				flat = append(flat, int(math.Round(math.Max(0, math.Min(100, w.sample(v, p[0], p[1]))))))
			}
		}
		out.CLC[t] = flat
		return nil
	})
	if err != nil {
		return nil, err
	}
	if meta.Surface {
		if out.Surface, err = buildSurface(dir, meta, w, cols); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// buildSurface: t2m (°C, 2 m über Modellgelände), precip (mm in der Stunde vor dem Zeitschritt, Schritt 0 = 0),
// snow (% des Niederschlags als Schnee); je Zeitschritt ny*nx Werte.
func buildSurface(dir string, meta *RunMeta, w *window, cols [][2]float64) (*Surface, error) {
	n := meta.Steps + 1
	var fields [3][][]float64 // je Variable (Reihenfolge surfaceVars) und Zeitschritt
	for v := range fields {
		fields[v] = make([][]float64, n)
	}
	err := parallel(n*len(surfaceVars), func(i int) (err error) {
		t, v := i/len(surfaceVars), i%len(surfaceVars)
		fields[v][t], err = readSurface(surfaceFile(dir, meta.Run, surfaceVars[v], t), w)
		return err
	})
	if err != nil {
		return nil, err
	}
	temp, tot, snow := fields[0], fields[1], fields[2]
	diff := func(a [][]float64, t int) []float64 { // Zuwachs der akkumulierten Werte seit t-1
		out := make([]float64, len(a[t]))
		if t > 0 {
			for i := range out {
				out[i] = math.Max(0, a[t][i]-a[t-1][i])
			}
		}
		return out
	}
	s := &Surface{T2m: make([][]float64, n), Precip: make([][]float64, n), Snow: make([][]int, n)}
	for t := range n {
		rate, srate := diff(tot, t), diff(snow, t)
		for _, p := range cols {
			r := w.sample(rate, p[0], p[1])
			share := 0
			if r > 0.005 {
				share = int(math.Round(100 * math.Min(r, w.sample(srate, p[0], p[1])) / r))
			}
			s.T2m[t] = append(s.T2m[t], round(w.sample(temp[t], p[0], p[1])-273.15, 1))
			s.Precip[t] = append(s.Precip[t], round(r, 2))
			s.Snow[t] = append(s.Snow[t], share)
		}
	}
	return s, nil
}

// locPrefix: Ortsdateien gelten für einen Lauf mit einer bestimmten Stundenzahl.
func locPrefix(m *RunMeta) string { return fmt.Sprintf("%s_h%d_", m.Run, m.Steps) }

// ---------------------------------------------------------------- Datei-Cache pro Ort

// keyedMutex verhindert, dass gleichzeitige Anfragen für denselben Ort doppelt rechnen.
type keyedMutex struct{ m sync.Map }

func (k *keyedMutex) lock(key string) func() {
	v, _ := k.m.LoadOrStore(key, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}
