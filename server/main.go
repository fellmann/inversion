// Backend der 3D-Wolkenansicht: JSON-API, statische Dateien und Aktualisierung des ICON-D2-Caches.
package main

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // Zeitzonen auch ohne Systemdaten (leeres Image)
)

type Config struct {
	DefaultPlace  Place
	HalfSize      int     // halbe Kantenlänge des Gebiets in m (20 x 20 km)
	Cell          int     // horizontale Zellgröße des Zwischenformats in m
	TerrainRes    int     // Terrain-Auflösung in m
	MaxHeight     float64 // Wolken oberhalb (m ü. NN) werden ignoriert
	DEMZoom       int
	MaxLocations  int // zwischengespeicherte Orte, älteste werden gelöscht
	CheckInterval time.Duration
	Parallel      int // gleichzeitige Downloads

	Addr, CacheDir, PublicDir string
	DWDBase, DEMURL           string
	Location                  *time.Location // für "bis morgen 15 Uhr"
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func loadConfig() (Config, error) {
	c := Config{
		DefaultPlace: Place{47.9959, 7.8522}, // Freiburg, Münster; per ?lat=&lon= überschreibbar
		HalfSize:     10000, Cell: 1000, TerrainRes: 100, MaxHeight: 12000, DEMZoom: 12,
		MaxLocations: 40, CheckInterval: 10 * time.Minute,
		Addr:      env("ADDR", ":8080"),
		CacheDir:  env("CACHE_DIR", "cache"),
		PublicDir: env("PUBLIC_DIR", "public"),
		DWDBase:   env("DWD_BASE", "https://opendata.dwd.de/weather/nwp/icon-d2/grib"),
		DEMURL:    env("DEM_URL", "https://s3.amazonaws.com/elevation-tiles-prod/terrarium/{z}/{x}/{y}.png"),
	}
	var err error
	if c.Parallel, err = strconv.Atoi(env("PARALLEL", "8")); err != nil {
		return c, fmt.Errorf("PARALLEL: %w", err)
	}
	c.Location, err = time.LoadLocation(env("TIMEZONE", "Europe/Berlin"))
	return c, err
}

type server struct {
	cfg   Config
	upd   *Updater
	locks keyedMutex
	slots chan struct{} // begrenzt gleichzeitige Ortsberechnungen (Speicher)
}

func newServer(cfg Config) *server {
	return &server{cfg: cfg, upd: newUpdater(cfg), slots: make(chan struct{}, 2)}
}

func (s *server) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/status", s.status)
	mux.HandleFunc("GET /api/clouds", s.clouds)
	mux.HandleFunc("GET /api/terrain", s.terrain)
	static := http.FileServer(http.Dir(s.cfg.PublicDir))
	mux.Handle("GET /", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		static.ServeHTTP(w, r)
	}))
	return mux
}

func writeStatus(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, msg string) {
	writeStatus(w, code, map[string]string{"state": "error", "message": msg})
}

// sendJSON liefert fertige JSON-Daten, wenn möglich komprimiert.
func sendJSON(w http.ResponseWriter, r *http.Request, data []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Vary", "Accept-Encoding")
	if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		w.Write(data)
		return
	}
	w.Header().Set("Content-Encoding", "gzip")
	gz, _ := gzip.NewWriterLevel(w, gzip.BestSpeed)
	gz.Write(data)
	gz.Close()
}

// place liest ?lat=&lon= (Standard: Config); auf 3 Nachkommastellen gerundet (~100 m, Cache-Schlüssel).
func (s *server) place(r *http.Request) (Place, error) {
	p := s.cfg.DefaultPlace
	for key, dst := range map[string]*float64{"lat": &p.Lat, "lon": &p.Lon} {
		if q := r.URL.Query(); q.Has(key) {
			v, err := strconv.ParseFloat(q.Get(key), 64)
			if err != nil {
				return p, errors.New("Ungültige Koordinaten")
			}
			*dst = v
		}
	}
	if !(math.Abs(p.Lat) <= 85 && math.Abs(p.Lon) <= 180) { // schließt auch NaN aus
		return p, errors.New("Ungültige Koordinaten")
	}
	return Place{round(p.Lat, 3), round(p.Lon, 3)}, nil
}

func (s *server) status(w http.ResponseWriter, r *http.Request) {
	s.upd.Trigger() // gedrosselte Prüfung auf neue Daten
	w.Header().Set("Cache-Control", "no-store")
	writeStatus(w, http.StatusOK, s.upd.Status())
}

func (s *server) clouds(w http.ResponseWriter, r *http.Request) {
	p, err := s.place(r)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	s.upd.Trigger()
	data, name, err := s.location(p)
	switch {
	case errors.Is(err, fs.ErrNotExist) && name == "":
		st := s.upd.Status()
		if st.State == "idle" {
			st.State = "building"
		}
		w.Header().Set("Retry-After", "3")
		writeStatus(w, http.StatusAccepted, st)
	case errors.Is(err, errOutOfDomain):
		fail(w, http.StatusUnprocessableEntity, err.Error())
	case err != nil:
		log.Printf("Ortsdaten %v: %v", p, err)
		fail(w, http.StatusInternalServerError, "Wetterdaten konnten nicht berechnet werden")
	default:
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("ETag", `W/"`+name+`"`)
		if r.Header.Get("If-None-Match") == `W/"`+name+`"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		sendJSON(w, r, data)
	}
}

// location liefert die (bei Bedarf berechneten) Wolkendaten des Orts.
// Ohne nutzbaren Lauf: fs.ErrNotExist und leerer Name.
func (s *server) location(p Place) ([]byte, string, error) {
	s.upd.files.RLock()
	defer s.upd.files.RUnlock()
	meta := latestMeta(s.cfg.CacheDir)
	if meta == nil {
		return nil, "", fs.ErrNotExist
	}
	name := fmt.Sprintf("%s%.3f_%.3f.json", locPrefix(meta), p.Lat, p.Lon)
	data, err := s.cached("loc", name, func([]byte) bool { return true }, func() (any, error) {
		return buildLocation(s.cfg, meta, p)
	})
	return data, name, err
}

// cached liest dir/name aus dem Cache oder erzeugt die Datei.
func (s *server) cached(dir, name string, valid func([]byte) bool, build func() (any, error)) ([]byte, error) {
	d := filepath.Join(s.cfg.CacheDir, dir)
	f := filepath.Join(d, name)
	defer s.locks.lock(f)()
	if data, err := os.ReadFile(f); err == nil && valid(data) {
		os.Chtimes(f, time.Time{}, time.Now()) // zuletzt benutzt
		return data, nil
	}
	s.slots <- struct{}{}
	defer func() { <-s.slots }()
	v, err := build()
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(d, 0o755); err != nil {
		return nil, err
	}
	if err := writeFile(f, data); err != nil {
		return nil, err
	}
	prune(d, s.cfg.MaxLocations)
	return data, nil
}

// prune behält nur die zuletzt benutzten max Dateien.
func prune(dir string, max int) {
	files, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	if len(files) <= max {
		return
	}
	age := map[string]time.Time{}
	for _, f := range files {
		if i, err := os.Stat(f); err == nil {
			age[f] = i.ModTime()
		}
	}
	sort.Slice(files, func(i, j int) bool { return age[files[i]].After(age[files[j]]) })
	for _, f := range files[max:] {
		os.Remove(f)
	}
}

func (s *server) terrain(w http.ResponseWriter, r *http.Request) {
	p, err := s.place(r)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	valid := func(data []byte) bool {
		var t struct {
			WaterV int `json:"water_v"`
		}
		return json.Unmarshal(data, &t) == nil && t.WaterV >= waterVersion
	}
	data, err := s.cached("terrain", fmt.Sprintf("%.3f_%.3f.json", p.Lat, p.Lon), valid, func() (any, error) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		return buildTerrain(ctx, s.cfg, s.upd.client, p)
	})
	if err != nil {
		log.Printf("Gelände %v: %v", p, err)
		fail(w, http.StatusBadGateway, "Gelände konnte nicht geladen werden")
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=86400")
	sendJSON(w, r, data)
}

func main() {
	cfg, err := loadConfig()
	if err != nil {
		log.Fatal(err)
	}
	srv := &http.Server{Addr: cfg.Addr, Handler: newServer(cfg).handler(),
		ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	log.Printf("Server auf %s (Cache %s)", cfg.Addr, cfg.CacheDir)
	log.Fatal(srv.ListenAndServe())
}
