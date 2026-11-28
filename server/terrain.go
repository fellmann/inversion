package main

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"io"
	"math"
	"net/http"
	"strings"
)

// Geländemodell aus AWS-Terrarium-Kacheln (SRTM/Copernicus etc.) auf regelmäßiges Gitter resampled.

const waterVersion = 2 // ältere Cache-Dateien (andere Abtastung) werden neu berechnet
const demPixel = 25.0  // ungefähre Größe eines DEM-Pixels in m (Zoom 12)

type Terrain struct {
	Source string `json:"source"`
	Center Place  `json:"center"`
	Res    int    `json:"res"`
	NX     int    `json:"nx"`
	NY     int    `json:"ny"`
	X0     int    `json:"x0"`
	Y0     int    `json:"y0"`
	// Zeilenweise von Süd nach Nord, innerhalb der Zeile von West nach Ost; Meter ü. NN
	Heights []int `json:"heights"`
	// Wasseranteil je Gitterpunkt (Zelle res x res), gleiche Reihenfolge wie Heights: Ziffer 0..9 = 0..100 %
	Water  string `json:"water"`
	WaterV int    `json:"water_v"`
}

type mosaic struct {
	w, h int
	v    []float64
}

// at liefert NaN außerhalb des Mosaiks.
func (m *mosaic) at(x, y int) float64 {
	if x < 0 || y < 0 || x >= m.w || y >= m.h {
		return math.NaN()
	}
	return m.v[y*m.w+x]
}

// put dekodiert eine Terrarium-Kachel (Höhe = R*256 + G + B/256 - 32768) an Position (ox, oy).
func (m *mosaic) put(img image.Image, ox, oy int) error {
	var pix []byte
	var stride int
	switch i := img.(type) {
	case *image.RGBA:
		pix, stride = i.Pix, i.Stride
	case *image.NRGBA:
		pix, stride = i.Pix, i.Stride
	default:
		return fmt.Errorf("DEM-Kachel: unerwartetes PNG-Format %T", img)
	}
	if b := img.Bounds(); b.Dx() != 256 || b.Dy() != 256 {
		return fmt.Errorf("DEM-Kachel: unerwartete Größe %v", b)
	}
	for y := range 256 {
		for x := range 256 {
			p := pix[y*stride+4*x:]
			m.v[(oy+y)*m.w+ox+x] = float64(p[0])*256 + float64(p[1]) + float64(p[2])/256 - 32768
		}
	}
	return nil
}

func fetchTile(ctx context.Context, client *http.Client, url string) (image.Image, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", res.StatusCode)
	}
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}
	return png.Decode(bytes.NewReader(b))
}

func buildTerrain(ctx context.Context, cfg Config, client *http.Client, c Place) (*Terrain, error) {
	z := cfg.DEMZoom
	n := float64(int(1) << z)
	res, hs := cfg.TerrainRes, cfg.HalfSize
	steps := 2*hs/res + 1

	// Kachel-Pixelkoordinaten (global) für Lat/Lon
	pix := func(lat, lon float64) (float64, float64) {
		return (lon + 180) / 360 * n * 256, (1 - math.Asinh(math.Tan(lat*math.Pi/180))/math.Pi) / 2 * n * 256
	}
	latS, lonW := c.toLatLon(float64(-hs), float64(-hs))
	latN, lonE := c.toLatLon(float64(hs), float64(hs))
	px0, py1 := pix(latS, lonW)
	px1, py0 := pix(latN, lonE)
	tx0, tx1 := int(math.Floor(px0/256)), int(math.Floor(px1/256))
	ty0, ty1 := int(math.Floor(py0/256)), int(math.Floor(py1/256))

	nx, ny := tx1-tx0+1, ty1-ty0+1
	m := &mosaic{w: nx * 256, h: ny * 256}
	m.v = make([]float64, m.w*m.h)
	err := parallel(nx*ny, func(i int) error {
		url := strings.NewReplacer("{z}", fmt.Sprint(z), "{x}", fmt.Sprint(tx0+i%nx), "{y}", fmt.Sprint(ty0+i/nx)).Replace(cfg.DEMURL)
		img, err := fetchTile(ctx, client, url)
		if err != nil {
			return fmt.Errorf("DEM-Kachel nicht ladbar: %s: %w", url, err)
		}
		return m.put(img, i%nx*256, i/nx*256) // Kacheln schreiben in getrennte Bereiche
	})
	if err != nil {
		return nil, err
	}

	// Statt nur einen Punkt abzutasten, wird jede Gitterzelle (res x res) flächig ausgewertet:
	// Mittel/Minimum/Maximum der DEM-Pixel in der Zelle und Anteil der Wasserpixel.
	// Wasser: Pixel, die zu ihren 4 Nachbarn exakt höhengleich sind (Seen, breite Flüsse, Meer sind im DEM flach).
	half := max(1, int(math.Round(float64(res)/2/demPixel))) // DEM-Pixel je halber Zelle (~2)
	size := steps * steps
	mean, lo, hi, water := make([]float64, size), make([]float64, size), make([]float64, size), make([]float64, size)
	for j := range steps {
		for i := range steps {
			lat, lon := c.toLatLon(float64(-hs+i*res), float64(-hs+j*res))
			fx, fy := pix(lat, lon)
			cx, cy := int(math.Round(fx))-tx0*256, int(math.Round(fy))-ty0*256
			sum, low, high, cnt, wet := 0.0, math.Inf(1), math.Inf(-1), 0, 0
			for y := cy - half; y < cy+half; y++ {
				for x := cx - half; x < cx+half; x++ {
					v := m.at(x, y)
					if math.IsNaN(v) {
						continue
					}
					sum, low, high = sum+v, math.Min(low, v), math.Max(high, v)
					cnt++
					// Vergleiche mit NaN (außerhalb) sind immer falsch
					if math.Abs(v-m.at(x-1, y)) < 0.02 && math.Abs(v-m.at(x+1, y)) < 0.02 &&
						math.Abs(v-m.at(x, y-1)) < 0.02 && math.Abs(v-m.at(x, y+1)) < 0.02 {
						wet++
					}
				}
			}
			if k := j*steps + i; cnt > 0 {
				mean[k], lo[k], hi[k], water[k] = sum/float64(cnt), low, high, float64(wet)/float64(cnt)
			}
		}
	}

	// Spitzen und Täler erhalten: an lokalen Maxima (Mittel über dem der 8 Nachbarn) Richtung Zellmaximum,
	// an lokalen Minima Richtung Zellminimum. An gleichmäßigen Hängen (Differenz ~0) bleibt es beim Mittelwert.
	heights := make([]int, size)
	digits := make([]byte, size)
	for j := range steps {
		for i := range steps {
			k := j*steps + i
			nb, cnt := 0.0, 0
			for dj := -1; dj <= 1; dj++ {
				for di := -1; di <= 1; di++ {
					if (di != 0 || dj != 0) && j+dj >= 0 && j+dj < steps && i+di >= 0 && i+di < steps {
						nb += mean[(j+dj)*steps+i+di]
						cnt++
					}
				}
			}
			t := math.Max(-1, math.Min(1, (mean[k]-nb/float64(cnt))/5)) // 5 m über den Nachbarn = voller Effekt
			h := mean[k]
			if t > 0 {
				h += t * 0.5 * (hi[k] - mean[k])
			} else {
				h += t * 0.5 * (mean[k] - lo[k])
			}
			heights[k] = int(math.Round(h))
			digits[k] = '0' + byte(math.Round(math.Min(1, water[k])*9))
		}
	}
	return &Terrain{
		Source: "Terrarium DEM (AWS Open Data)", Center: c,
		Res: res, NX: steps, NY: steps, X0: -hs, Y0: -hs,
		Heights: heights, Water: string(digits), WaterV: waterVersion,
	}, nil
}
