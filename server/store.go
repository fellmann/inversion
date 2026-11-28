package main

import (
	"bytes"
	"compress/flate"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
)

// Ablage im Cacheverzeichnis (gesamtes Modellgebiet):
//   grid.json, bitmap.bin           Gitter + Gültigkeitsmaske (einmalig)
//   hhl/L<k>.gz, hhl/meta.json      Höhen der Halbflächen (einmalig, gepackte Rohwerte)
//   run_<run>/t<TTT>_k<KK>.gz       Bedeckung 0..100 % als Bytes je Schicht und Stunde
//   run_<run>/s_<var>_t<TTT>.gz     2D-Felder: Kopfzeile [R,E,D,bits] + gepackte Rohdaten
//   meta_<run>.json                 Lauf nutzbar bis Stunde "steps" (wird zuletzt geschrieben)
// Alle .gz-Dateien sind raw deflate.

// 2D-Felder (Einzelebene): 2-m-Temperatur, akkumulierter Gesamtniederschlag, akkumulierter Schneefall (grid-scale)
var surfaceVars = []string{"t_2m", "tot_prec", "snow_gsp"}

type RunMeta struct {
	Run     string `json:"run"` // YYYYMMDDHH (UTC)
	Steps   int    `json:"steps"`
	KS      []int  `json:"ks"` // clc-Schichten von unten nach oben
	Created int64  `json:"created"`
	Surface bool   `json:"surface"`
}

type GridMeta struct {
	Grid      Grid   `json:"grid"`
	BitmapMD5 string `json:"bitmap_md5"`
}

type LevelMeta struct {
	R     float64 `json:"R"`
	E     int     `json:"E"`
	D     int     `json:"D"`
	Const bool    `json:"const"`
	Bits  int     `json:"bits,omitempty"` // fehlt in älteren Caches: 16
}

func (l LevelMeta) packing() Packing {
	p := Packing{R: l.R, E: l.E, D: l.D, Bits: l.Bits}
	if l.Const {
		p.Bits = 0
	} else if p.Bits == 0 {
		p.Bits = 16
	}
	return p
}

type HHLMeta struct {
	KS     []int             `json:"ks"`
	Levels map[int]LevelMeta `json:"levels"`
}

func layerFile(dir, run string, t, k int) string {
	return filepath.Join(dir, "run_"+run, fmt.Sprintf("t%03d_k%02d.gz", t, k))
}

func surfaceFile(dir, run, v string, t int) string {
	return filepath.Join(dir, "run_"+run, fmt.Sprintf("s_%s_t%03d.gz", v, t))
}

func exists(f string) bool {
	_, err := os.Stat(f)
	return err == nil
}

// writeFile schreibt atomar (temporäre Datei + rename).
func writeFile(f string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(f), "*.part")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // nach erfolgreichem rename wirkungslos
	_, err = tmp.Write(data)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), f)
}

func writeJSON(f string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return writeFile(f, b)
}

func readJSON(f string, v any) error {
	b, err := os.ReadFile(f)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func deflate(data []byte) []byte {
	var buf bytes.Buffer
	w, _ := flate.NewWriter(&buf, 3) // Fehler nur bei ungültigem Level
	w.Write(data)
	w.Close()
	return buf.Bytes()
}

func readDeflate(f string) ([]byte, error) {
	r, err := os.Open(f)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(flate.NewReader(r))
}

// latestMeta: Meta des neuesten nutzbaren Laufs oder nil.
func latestMeta(dir string) *RunMeta {
	files, _ := filepath.Glob(filepath.Join(dir, "meta_*.json"))
	sort.Sort(sort.Reverse(sort.StringSlice(files)))
	for _, f := range files {
		var m RunMeta
		if readJSON(f, &m) == nil {
			return &m
		}
	}
	return nil
}
