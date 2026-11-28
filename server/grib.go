package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/bits"
)

// Minimaler GRIB2-Reader für DWD-Regular-Lat-Lon-Felder (Gitter-Template 3.0,
// Packung 5.0 "simple packing", optionale Bitmap).

type Grid struct {
	Lat0 float64 `json:"lat0"`
	Lon0 float64 `json:"lon0"` // Grad, Ostrichtung 0..360
	NI   int     `json:"ni"`
	NJ   int     `json:"nj"`
	DLat float64 `json:"dlat"`
	DLon float64 `json:"dlon"`
}

// Packing beschreibt gepackte Werte: (R + X * 2^E) / 10^D. Bits = 0 ist ein konstantes Feld ohne Daten.
type Packing struct {
	R    float64
	E, D int
	Bits int
}

// Value liefert den i-ten gepackten Wert aus data.
func (p Packing) Value(data []byte, i int) float64 {
	var x uint64
	switch p.Bits {
	case 0:
	case 16:
		x = uint64(binary.BigEndian.Uint16(data[2*i:]))
	default:
		for b, end := i*p.Bits, (i+1)*p.Bits; b < end; b++ {
			x = x<<1 | uint64(data[b>>3]>>(7-b&7)&1)
		}
	}
	return (p.R + math.Ldexp(float64(x), p.E)) / math.Pow10(p.D)
}

type Field struct {
	Grid Grid
	Packing
	Count  int    // Anzahl gepackter Werte (= gesetzte Bits der Bitmap)
	Bitmap []byte // Bit je Gitterpunkt (1 = Wert vorhanden) oder nil
	Data   []byte // nur Werte der gesetzten Punkte
}

// Vorzeichen-Betrag-Darstellung (GRIB: oberstes Bit = Vorzeichen)
func sm16(b []byte) int {
	v := int(binary.BigEndian.Uint16(b))
	if v&0x8000 != 0 {
		return -(v & 0x7fff)
	}
	return v
}

func sm32(b []byte) int {
	v := int64(binary.BigEndian.Uint32(b))
	if v&0x80000000 != 0 {
		return int(-(v & 0x7fffffff))
	}
	return int(v)
}

func parseGrib(d []byte) (*Field, error) {
	sec := map[byte][]byte{}
	for p := 16; p+5 <= len(d) && string(d[p:p+4]) != "7777"; {
		n := int(binary.BigEndian.Uint32(d[p:]))
		if n < 5 || p+n > len(d) {
			return nil, errors.New("GRIB2: abgeschnittene Sektion")
		}
		sec[d[p+4]] = d[p : p+n]
		p += n
	}
	g, s5, s6, s7 := sec[3], sec[5], sec[6], sec[7]
	if len(g) < 72 || len(s5) < 20 || len(s6) < 6 || len(s7) < 5 {
		return nil, errors.New("GRIB2: unvollständige Datei")
	}
	if g[71] != 64 {
		return nil, fmt.Errorf("GRIB2: unerwarteter Scanmodus %d", g[71])
	}
	if t := binary.BigEndian.Uint16(s5[9:]); t != 0 {
		return nil, fmt.Errorf("GRIB2: nur Simple Packing unterstützt (Template 5.%d)", t)
	}
	f := &Field{
		Packing: Packing{
			R:    float64(math.Float32frombits(binary.BigEndian.Uint32(s5[11:]))),
			E:    sm16(s5[15:]),
			D:    sm16(s5[17:]),
			Bits: int(s5[19]),
		},
		Count: int(binary.BigEndian.Uint32(s5[5:])),
		Data:  s7[5:],
	}
	f.Grid.NI = int(binary.BigEndian.Uint32(g[30:]))
	f.Grid.NJ = int(binary.BigEndian.Uint32(g[34:]))
	la1, lo1 := float64(sm32(g[46:]))/1e6, float64(sm32(g[50:]))/1e6
	la2, lo2 := float64(sm32(g[55:]))/1e6, float64(sm32(g[59:]))/1e6
	if f.Grid.NI < 2 || f.Grid.NJ < 2 {
		return nil, errors.New("GRIB2: ungültiges Gitter")
	}
	f.Grid.Lat0, f.Grid.Lon0 = la1, lo1
	f.Grid.DLat = (la2 - la1) / float64(f.Grid.NJ-1)
	f.Grid.DLon = math.Mod(lo2-lo1+360, 360) / float64(f.Grid.NI-1)
	if s6[5] == 0 {
		f.Bitmap = s6[6:]
	}
	if f.Bits > 32 || f.Count < 0 || f.Count > f.Grid.NI*f.Grid.NJ || len(f.Data)*8 < f.Count*f.Bits {
		return nil, fmt.Errorf("GRIB2: Datenteil passt nicht (%d Werte zu %d Bit)", f.Count, f.Bits)
	}
	return f, nil
}

// PercentBytes: Bedeckungsgrad 0..100 % als ein Byte je Wert.
func (f *Field) PercentBytes() []byte {
	out := make([]byte, f.Count)
	for i := range out {
		out[i] = byte(math.Round(math.Max(0, math.Min(100, f.Value(f.Data, i)))))
	}
	return out
}

// rank: Anzahl gesetzter Bits in bitmap[0:pos) = Index des Werts an Position pos im gepackten Feld.
func rank(bitmap []byte, pos int) int {
	c := 0
	for _, b := range bitmap[:pos>>3] {
		c += bits.OnesCount8(b)
	}
	if rem := pos & 7; rem != 0 {
		c += bits.OnesCount8(bitmap[pos>>3] >> (8 - rem))
	}
	return c
}

func isSet(bitmap []byte, pos int) bool { return bitmap[pos>>3]&(0x80>>(pos&7)) != 0 }
