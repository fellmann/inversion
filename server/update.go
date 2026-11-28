package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Updater: prüft (nur auf Anfrage der Web-App, gedrosselt) auf neue Daten und lädt sie im Hintergrund.

const maxSteps = 48 // Vorhersagelänge von ICON-D2

type Status struct {
	State   string `json:"state"` // idle, running, error
	Run     string `json:"run"`
	Steps   int    `json:"steps,omitempty"`
	Done    int    `json:"done"`
	Total   int    `json:"total"`
	Message string `json:"message"`
	Updated int64  `json:"updated"`
}

type Updater struct {
	cfg    Config
	client *http.Client

	mu        sync.Mutex
	status    Status
	running   bool
	lastCheck time.Time

	files sync.RWMutex // schützt Laufdaten: Lesen beim Ortsberechnen, exklusiv beim Löschen
}

func newUpdater(cfg Config) *Updater {
	return &Updater{cfg: cfg, client: &http.Client{Timeout: 2 * time.Minute}, status: Status{State: "idle"}}
}

// neededSteps: Daten bis zum nächsten Tag 15 Uhr (Ortszeit), mindestens 24 h ab jetzt.
// Zu den 24 h kommen 3 h Reserve bis zum nächsten Modelllauf.
func neededSteps(run string, now time.Time, loc *time.Location) (int, error) {
	t0, err := time.Parse("2006010215", run)
	if err != nil {
		return 0, err
	}
	end := now.Add(27 * time.Hour)
	local := now.In(loc)
	tomorrow := time.Date(local.Year(), local.Month(), local.Day()+1, 15, 0, 0, 0, loc)
	if tomorrow.After(end) {
		end = tomorrow
	}
	steps := int(math.Ceil(end.Sub(t0).Hours()))
	return max(24, min(maxSteps, steps)), nil
}

// Status liefert den Zustand; im Ruhezustand mit dem aktuell nutzbaren Lauf.
func (u *Updater) Status() Status {
	u.mu.Lock()
	s := u.status
	u.mu.Unlock()
	if s.State == "idle" {
		if m := latestMeta(u.cfg.CacheDir); m != nil {
			s.Run, s.Steps = m.Run, m.Steps
		}
	}
	return s
}

func (u *Updater) setStatus(state, run string, done, total int, msg string) {
	u.mu.Lock()
	u.status = Status{State: state, Run: run, Done: done, Total: total, Message: msg, Updated: time.Now().Unix()}
	u.mu.Unlock()
}

// Trigger startet die Prüfung im Hintergrund: höchstens alle CheckInterval,
// solange noch keine Daten vorliegen höchstens einmal pro Minute.
func (u *Updater) Trigger() {
	interval := u.cfg.CheckInterval
	if latestMeta(u.cfg.CacheDir) == nil {
		interval = time.Minute
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.running || time.Since(u.lastCheck) < interval {
		return
	}
	u.running, u.lastCheck = true, time.Now()
	go func() {
		defer func() {
			if r := recover(); r != nil {
				u.setStatus("error", "", 0, 0, fmt.Sprint(r))
			}
			u.mu.Lock()
			u.running = false
			u.mu.Unlock()
		}()
		if err := u.refresh(context.Background(), time.Now()); err != nil {
			log.Printf("Aktualisierung fehlgeschlagen: %v", err)
			u.setStatus("error", "", 0, 0, err.Error())
		}
	}()
}

func (u *Updater) refresh(ctx context.Context, now time.Time) error {
	if err := os.MkdirAll(u.cfg.CacheDir, 0o755); err != nil {
		return err
	}
	cur := latestMeta(u.cfg.CacheDir)
	run := u.latestRun(ctx, now)
	if run == "" {
		return errors.New("kein vollständiger ICON-D2-Lauf beim DWD gefunden")
	}
	if cur != nil && run < cur.Run {
		run = cur.Run // nie auf einen älteren Lauf zurückfallen
	}
	steps, err := neededSteps(run, now, u.cfg.Location)
	if err != nil {
		return err
	}
	return u.build(ctx, run, steps)
}

// ---------------------------------------------------------------- Läufe / URLs

func (u *Updater) url(run, variable string, step, level int, invariant bool) string {
	kind := "model-level"
	if invariant {
		kind, step = "time-invariant", 0
	}
	return fmt.Sprintf("%s/%s/%s/icon-d2_germany_regular-lat-lon_%s_%s_%03d_%d_%s.grib2.bz2",
		u.cfg.DWDBase, run[8:], variable, kind, run, step, level, variable)
}

func (u *Updater) url2d(run, variable string, step int) string {
	return fmt.Sprintf("%s/%s/%s/icon-d2_germany_regular-lat-lon_single-level_%s_%03d_2d_%s.grib2.bz2",
		u.cfg.DWDBase, run[8:], variable, run, step, variable)
}

func (u *Updater) head(ctx context.Context, url string) bool {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
	if err != nil {
		return false
	}
	res, err := u.client.Do(req)
	if err != nil {
		return false
	}
	res.Body.Close()
	return res.StatusCode == http.StatusOK
}

// latestRun: neuester vollständig (bis Stunde 48) veröffentlichter Lauf oder "".
func (u *Updater) latestRun(ctx context.Context, now time.Time) string {
	t := now.UTC().Truncate(3 * time.Hour)
	for i := 0; i < 8; i, t = i+1, t.Add(-3*time.Hour) {
		run := t.Format("2006010215")
		if u.head(ctx, u.url(run, "clc", maxSteps, 1, false)) && u.head(ctx, u.url(run, "clc", maxSteps, 65, false)) &&
			u.head(ctx, u.url2d(run, "tot_prec", maxSteps)) {
			return run
		}
	}
	return ""
}

// fetch lädt eine .grib2.bz2-Datei und dekodiert sie.
func (u *Updater) fetch(ctx context.Context, url string) (*Field, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	res, err := u.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", res.StatusCode)
	}
	packed, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}
	raw, err := bunzip2(packed)
	if err != nil {
		return nil, err
	}
	return parseGrib(raw)
}

type task struct {
	url  string
	save func(*Field) error
}

// download verarbeitet die Aufgaben parallel; bricht nach dem ersten Fehler ab.
// Bereits gespeicherte Dateien bleiben, ein neuer Versuch setzt dort fort.
func (u *Updater) download(ctx context.Context, tasks []task, progress func(done int)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		first error
		done  int
	)
	queue := make(chan task)
	for range max(1, u.cfg.Parallel) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for t := range queue {
				err := func() (err error) {
					defer func() {
						if r := recover(); r != nil {
							err = fmt.Errorf("%v", r)
						}
					}()
					f, err := u.fetch(ctx, t.url)
					if err != nil {
						return err
					}
					return t.save(f)
				}()
				mu.Lock()
				if err != nil {
					if first == nil {
						first = fmt.Errorf("%s: %w", t.url[strings.LastIndex(t.url, "/")+1:], err)
						cancel()
					}
				} else {
					done++
					progress(done)
				}
				mu.Unlock()
			}
		}()
	}
feed:
	for _, t := range tasks {
		select {
		case queue <- t:
		case <-ctx.Done():
			break feed
		}
	}
	close(queue)
	wg.Wait()
	if first == nil {
		return ctx.Err()
	}
	return first
}

// ---------------------------------------------------------------- Statische Felder (hhl)

// ensureStatic lädt einmalig Gitter, Bitmap und Schichthöhen für das ganze Gebiet.
func (u *Updater) ensureStatic(ctx context.Context, run string) (*HHLMeta, *GridMeta, error) {
	dir := u.cfg.CacheDir
	var hm HHLMeta
	var gm GridMeta
	if readJSON(filepath.Join(dir, "hhl", "meta.json"), &hm) == nil && readJSON(filepath.Join(dir, "grid.json"), &gm) == nil {
		return &hm, &gm, nil
	}
	if err := os.MkdirAll(filepath.Join(dir, "hhl"), 0o755); err != nil {
		return nil, nil, err
	}
	hm = HHLMeta{Levels: map[int]LevelMeta{}}
	mins := map[int]float64{}
	var bitmap []byte
	var mu sync.Mutex
	var tasks []task
	for k := 1; k <= 66; k++ {
		tasks = append(tasks, task{u.url(run, "hhl", 0, k, true), func(f *Field) error {
			if f.Bitmap == nil {
				return errors.New("hhl: Bitmap fehlt")
			}
			low := math.Inf(1)
			for i := range f.Count {
				low = math.Min(low, f.Value(f.Data, i))
			}
			if f.Bits != 0 {
				if err := writeFile(filepath.Join(dir, "hhl", fmt.Sprintf("L%d.gz", k)), deflate(f.Data)); err != nil {
					return err
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if bitmap == nil {
				bitmap, gm.Grid = f.Bitmap, f.Grid
			} else if !bytes.Equal(bitmap, f.Bitmap) {
				return errors.New("hhl: abweichende Bitmap")
			}
			hm.Levels[k] = LevelMeta{R: f.R, E: f.E, D: f.D, Const: f.Bits == 0, Bits: f.Bits}
			mins[k] = low
			return nil
		}})
	}
	u.setStatus("running", run, 0, len(tasks), "Lade Höhenfelder (hhl)")
	err := u.download(ctx, tasks, func(done int) { u.setStatus("running", run, done, len(tasks), "Lade Höhenfelder (hhl)") })
	if err != nil {
		return nil, nil, err
	}
	// Schicht k liegt zwischen Halbfläche k (oben) und k+1 (unten); behalten, wenn irgendwo unter MaxHeight
	for k := 65; k >= 1; k-- {
		if mins[k+1] < u.cfg.MaxHeight {
			hm.KS = append(hm.KS, k)
		}
	}
	sum := md5.Sum(bitmap)
	gm.BitmapMD5 = hex.EncodeToString(sum[:])
	if err := writeFile(filepath.Join(dir, "bitmap.bin"), bitmap); err != nil {
		return nil, nil, err
	}
	if err := writeJSON(filepath.Join(dir, "grid.json"), gm); err != nil {
		return nil, nil, err
	}
	return &hm, &gm, writeJSON(filepath.Join(dir, "hhl", "meta.json"), hm)
}

// ---------------------------------------------------------------- Build

// build lädt den Lauf bis mindestens Stunde steps bzw. ergänzt fehlende Stunden.
func (u *Updater) build(ctx context.Context, run string, steps int) error {
	dir := u.cfg.CacheDir
	var old *RunMeta
	var m RunMeta
	if readJSON(filepath.Join(dir, "meta_"+run+".json"), &m) == nil {
		old = &m
		if old.Surface && old.Steps >= steps {
			u.setStatus("idle", run, 0, 0, "aktuell")
			return nil
		}
		steps = max(steps, old.Steps)
	}
	hm, gm, err := u.ensureStatic(ctx, run)
	if err != nil {
		return err
	}
	ks := hm.KS
	if old != nil {
		ks = old.KS
	}
	if err := os.MkdirAll(filepath.Join(dir, "run_"+run), 0o755); err != nil {
		return err
	}

	check := func(f *Field) error {
		sum := md5.Sum(f.Bitmap)
		if f.Bitmap == nil || hex.EncodeToString(sum[:]) != gm.BitmapMD5 {
			return errors.New("Gültigkeitsmaske weicht ab")
		}
		return nil
	}
	var tasks []task
	total := 0
	for t := 0; t <= steps; t++ {
		for _, k := range ks {
			total++
			if file := layerFile(dir, run, t, k); !exists(file) {
				tasks = append(tasks, task{u.url(run, "clc", t, k, false), func(f *Field) error {
					if err := check(f); err != nil {
						return err
					}
					return writeFile(file, deflate(f.PercentBytes()))
				}})
			}
		}
		for _, v := range surfaceVars {
			total++
			if file := surfaceFile(dir, run, v, t); !exists(file) {
				tasks = append(tasks, task{u.url2d(run, v, t), func(f *Field) error {
					if err := check(f); err != nil {
						return err
					}
					hdr, err := json.Marshal([]any{f.R, f.E, f.D, f.Bits})
					if err != nil {
						return err
					}
					return writeFile(file, deflate(slices.Concat(hdr, []byte("\n"), f.Data)))
				}})
			}
		}
	}
	had := total - len(tasks)
	u.setStatus("running", run, had, total, "Lade ICON-D2")
	err = u.download(ctx, tasks, func(done int) { u.setStatus("running", run, had+done, total, "Lade ICON-D2") })
	if err != nil {
		return err
	}

	meta := RunMeta{Run: run, Steps: steps, KS: ks, Created: time.Now().Unix(), Surface: true}
	if old != nil {
		meta.Created = old.Created
	}
	u.files.Lock()
	defer u.files.Unlock()
	if err := writeJSON(filepath.Join(dir, "meta_"+run+".json"), meta); err != nil {
		return err
	}
	u.cleanup(meta)
	u.setStatus("idle", run, total, total, "fertig")
	return nil
}

// cleanup löscht alte Läufe, veraltete Ortsdateien und Reste abgebrochener Downloads.
func (u *Updater) cleanup(cur RunMeta) {
	dir := u.cfg.CacheDir
	remove := func(pattern string, keep func(name string) bool) {
		files, _ := filepath.Glob(filepath.Join(dir, pattern))
		for _, f := range files {
			if keep == nil || !keep(filepath.Base(f)) {
				if err := os.RemoveAll(f); err != nil {
					log.Printf("Aufräumen: %v", err)
				}
			}
		}
	}
	remove("meta_*.json", func(n string) bool { return n == "meta_"+cur.Run+".json" })
	remove("run_*", func(n string) bool { return n == "run_"+cur.Run })
	remove("loc/*.json", func(n string) bool { return strings.HasPrefix(n, locPrefix(&cur)) })
	remove("*.part", nil)
	remove("run_"+cur.Run+"/*.part", nil)
}
