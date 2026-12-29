// Package app wires configuration, clients, the engine and background jobs.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/leof28/hardlinkerr/internal/activity"
	"github.com/leof28/hardlinkerr/internal/config"
	"github.com/leof28/hardlinkerr/internal/ignore"
	"github.com/leof28/hardlinkerr/internal/jellystat"
	"github.com/leof28/hardlinkerr/internal/jobs"
	"github.com/leof28/hardlinkerr/internal/library"
	"github.com/leof28/hardlinkerr/internal/radarr"
	"github.com/leof28/hardlinkerr/internal/sonarr"
	"github.com/leof28/hardlinkerr/internal/tmdb"
	"github.com/leof28/hardlinkerr/internal/watch"
)

// App is the application core shared by the web UI, cron and CLI.
type App struct {
	Cfg    *config.Store
	Log    *slog.Logger
	Act    *activity.Store
	Ignore *ignore.Store
	TMDB   *tmdb.Client
	Watch  *watch.Provider
	Jobs   *jobs.Manager
	DryRun bool
	// Version is shown in the UI.
	Version string

	mu       sync.RWMutex
	index    *library.Index
	plan     *library.Plan
	series   library.SeriesReport
	seriesAt time.Time
	lastAuto string // last automatic-cleanup outcome

	pendingMu sync.Mutex
	pending   map[string]bool // movie folders queued by webhooks while busy
}

// New builds the app and restores the last persisted index.
func New(cfg *config.Store, log *slog.Logger, dryRun bool) *App {
	c := cfg.Get()
	a := &App{
		Cfg: cfg, Log: log, DryRun: dryRun || c.DryRun,
		Act:     activity.New(c.ConfigDir),
		Ignore:  ignore.New(c.ConfigDir),
		TMDB:    tmdb.New(c.ConfigDir),
		Watch:   watch.New(c.ConfigDir),
		Jobs:    jobs.New(),
		pending: map[string]bool{},
	}
	a.TMDB.Configure(c.TMDBAPIKey, c.TMDBCountry, c.TMDBCacheDays)
	if ix := library.LoadIndex(c.ConfigDir); ix != nil {
		a.setIndex(ix)
	}
	a.Jobs.OnIdle(a.drainPending)
	return a
}

// Snapshot returns the current index and plan (may be nil before the first scan).
func (a *App) Snapshot() (*library.Index, *library.Plan) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.index, a.plan
}

// Series returns the last series check.
func (a *App) Series() (library.SeriesReport, time.Time) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.series, a.seriesAt
}

// LastAuto returns the outcome of the last automatic cleanup attempt.
func (a *App) LastAuto() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.lastAuto
}

func (a *App) setIndex(ix *library.Index) *library.Plan {
	plan := library.Compute(ix, a.Cfg.Get(), a.Ignore.Load().Movies)
	a.mu.Lock()
	a.index, a.plan = ix, plan
	a.mu.Unlock()
	return plan
}

// Recompute refreshes the plan after a settings or ignore-list change (no I/O).
func (a *App) Recompute() {
	a.mu.RLock()
	ix := a.index
	a.mu.RUnlock()
	if ix != nil {
		a.setIndex(ix)
	}
}

// ConfigChanged must be called after settings are saved.
func (a *App) ConfigChanged() {
	c := a.Cfg.Get()
	a.TMDB.Configure(c.TMDBAPIKey, c.TMDBCountry, c.TMDBCacheDays)
	a.Recompute()
}

func (a *App) scanner(cfg config.Config, report library.ProgressFunc) *library.Scanner {
	var jelly *jellystat.Client
	if cfg.JellystatConfigured() {
		jelly = jellystat.New(cfg.JellystatURL, cfg.JellystatAPIKey, nil)
	}
	var tc *tmdb.Client
	if cfg.TMDBAPIKey != "" {
		tc = a.TMDB
	}
	return &library.Scanner{Cfg: cfg, Radarr: a.Radarr(cfg), TMDB: tc, Jelly: jelly, Watch: a.Watch, Log: a.Log, Progress: report}
}

// Radarr returns a client for the current settings.
func (a *App) Radarr(cfg config.Config) *radarr.Client {
	return radarr.New(cfg.RadarrURL, cfg.RadarrAPIKey, nil)
}

// Sonarr returns a client for the current settings.
func (a *App) Sonarr(cfg config.Config) *sonarr.Client {
	return sonarr.New(cfg.SonarrURL, cfg.SonarrAPIKey, nil)
}

// SyncOptions selects what a sync does.
type SyncOptions struct {
	Trigger string   // "manuel", "cron", "webhook", "démarrage"
	Folders []string // nil = full scan
	Link    bool     // create missing hardlinks
	Clean   bool     // run automatic cleanup when mode == auto
}

// Sync scans, links and (in auto mode) cleans. It runs synchronously.
func (a *App) Sync(ctx context.Context, report func(string, int, int), opt SyncOptions) (string, error) {
	cfg := a.Cfg.Get()
	if !cfg.RadarrConfigured() {
		return "", errors.New("Radarr n'est pas configuré (Paramètres → Connexions)")
	}
	a.mu.RLock()
	prev := a.index
	a.mu.RUnlock()

	sc := a.scanner(cfg, report)
	var ix *library.Index
	var err error
	if opt.Folders != nil {
		ix, err = sc.Partial(ctx, prev, opt.Folders)
	} else {
		ix, err = sc.Full(ctx)
	}
	if err != nil {
		a.Act.Add(activity.Error, "scan", "Scan échoué : "+err.Error(), map[string]any{"trigger": opt.Trigger})
		return "", err
	}
	plan := a.setIndex(ix)
	var parts []string
	scope := "complet"
	if opt.Folders != nil {
		scope = fmt.Sprintf("%d film(s)", len(opt.Folders))
	}
	parts = append(parts, fmt.Sprintf("Scan %s : %d films, %d fichiers en %s", scope, plan.Stats.Movies, ix.FilesSeen, ix.Duration.Round(time.Millisecond)))

	ex := &library.Executor{Cfg: cfg, Log: a.Log, DryRun: a.DryRun, Progress: report}
	touched := map[string]bool{}

	if opt.Link && len(plan.Links) > 0 {
		r := ex.Link(ctx, plan.Links)
		for _, t := range r.Touched {
			touched[t] = true
		}
		parts = append(parts, fmt.Sprintf("%d hardlink(s) créé(s)%s", r.Done, dryTag(r.DryRun)))
		lvl := activity.Success
		if r.Errors > 0 {
			lvl = activity.Error
			parts = append(parts, fmt.Sprintf("%d erreur(s)", r.Errors))
		}
		a.Act.Add(lvl, "hardlink", fmt.Sprintf("%d hardlink(s) créé(s)%s", r.Done, dryTag(r.DryRun)),
			map[string]any{"trigger": opt.Trigger, "errors": r.Samples, "movies": limit(r.Touched, 30)})
	}

	if opt.Clean && cfg.Cleanup.Mode == config.CleanupAuto && len(plan.Issues) > 0 {
		// Rebuild the plan after linking so freshly linked files are not flagged.
		if len(touched) > 0 && !a.DryRun {
			if ix2, err := sc.Partial(ctx, ix, keys(touched)); err == nil {
				ix = ix2
				plan = a.setIndex(ix)
			}
		}
		if err := library.SafetyCheck(ix, plan, cfg.Cleanup.SafetyPercent); err != nil {
			a.setLastAuto(err.Error())
			a.Act.Add(activity.Warning, "cleanup", err.Error(), nil)
			parts = append(parts, "nettoyage auto bloqué")
		} else {
			r := ex.Clean(ctx, plan.Issues)
			for _, t := range r.Touched {
				touched[t] = true
			}
			msg := fmt.Sprintf("Nettoyage auto : %d élément(s), %s libéré(s)%s", r.Done, HumanBytes(r.Bytes), dryTag(r.DryRun))
			if cfg.Cleanup.Quarantine {
				msg = fmt.Sprintf("Nettoyage auto : %d élément(s) mis en quarantaine%s", r.Done, dryTag(r.DryRun))
			}
			a.setLastAuto(msg)
			lvl := activity.Success
			if r.Errors > 0 {
				lvl = activity.Error
			}
			if r.Done > 0 || r.Errors > 0 {
				a.Act.Add(lvl, "cleanup", msg, map[string]any{"errors": r.Samples})
			}
			parts = append(parts, msg)
		}
	}

	if len(touched) > 0 && !a.DryRun {
		if ix2, err := sc.Partial(ctx, ix, keys(touched)); err == nil {
			ix = ix2
			plan = a.setIndex(ix)
		}
	}
	if err := library.SaveIndex(cfg.ConfigDir, ix); err != nil {
		a.Log.Warn("sauvegarde état", "err", err)
	}
	for _, w := range ix.Warnings {
		a.Act.Add(activity.Warning, "scan", w, nil)
	}
	summary := strings.Join(parts, " · ")
	if opt.Trigger != "démarrage" || len(touched) > 0 {
		a.Act.Add(activity.Info, "scan", summary, map[string]any{"trigger": opt.Trigger})
	}
	a.Log.Info("sync terminé", "summary", summary)
	return summary, nil
}

func (a *App) setLastAuto(s string) {
	a.mu.Lock()
	a.lastAuto = time.Now().Format("02/01 15:04") + " — " + s
	a.mu.Unlock()
}

// StartSync runs Sync as a background job.
func (a *App) StartSync(opt SyncOptions) error {
	label := "Synchronisation complète"
	if opt.Folders != nil {
		label = "Synchronisation de " + strings.Join(limit(opt.Folders, 3), ", ")
	} else if !opt.Link {
		label = "Analyse (sans modification)"
	}
	return a.Jobs.Start("sync", label, func(ctx context.Context, report func(string, int, int)) (string, error) {
		return a.Sync(ctx, report, opt)
	})
}

// QueueFolders schedules a partial sync for folders (webhooks), coalescing bursts.
func (a *App) QueueFolders(folders ...string) {
	a.pendingMu.Lock()
	for _, f := range folders {
		if f != "" {
			a.pending[f] = true
		}
	}
	a.pendingMu.Unlock()
	a.drainPending()
}

func (a *App) drainPending() {
	a.pendingMu.Lock()
	if len(a.pending) == 0 {
		a.pendingMu.Unlock()
		return
	}
	folders := keys(a.pending)
	a.pendingMu.Unlock()
	err := a.StartSync(SyncOptions{Trigger: "webhook", Folders: folders, Link: true, Clean: true})
	if err == nil {
		a.pendingMu.Lock()
		for _, f := range folders {
			delete(a.pending, f)
		}
		a.pendingMu.Unlock()
	}
}

// StartLink creates the pending hardlinks (optionally only for some movies) without rescanning everything.
func (a *App) StartLink(movies []string) error {
	label := "Création des hardlinks manquants"
	if len(movies) > 0 {
		label = "Hardlinks : " + strings.Join(limit(movies, 3), ", ")
	}
	return a.Jobs.Start("link", label, func(ctx context.Context, report func(string, int, int)) (string, error) {
		folders := movies
		if len(folders) == 0 {
			_, plan := a.Snapshot()
			if plan == nil {
				return a.Sync(ctx, report, SyncOptions{Trigger: "manuel", Link: true})
			}
			set := map[string]bool{}
			for _, l := range plan.Links {
				set[l.Movie] = true
			}
			if len(set) == 0 {
				return "Aucun hardlink manquant", nil
			}
			folders = keys(set)
		}
		return a.Sync(ctx, report, SyncOptions{Trigger: "manuel", Folders: folders, Link: true})
	})
}

// StartClean removes the selected issues (by ID) as a background job.
func (a *App) StartClean(ids []string) error {
	_, plan := a.Snapshot()
	if plan == nil {
		return errors.New("aucun scan disponible")
	}
	want := map[string]bool{}
	for _, id := range ids {
		want[id] = true
	}
	var sel []library.Issue
	for _, iss := range plan.Issues {
		if want[iss.ID] {
			sel = append(sel, iss)
		}
	}
	if len(sel) == 0 {
		return errors.New("aucun élément sélectionné (la liste a peut-être changé, actualisez)")
	}
	return a.Jobs.Start("clean", fmt.Sprintf("Nettoyage de %d élément(s)", len(sel)), func(ctx context.Context, report func(string, int, int)) (string, error) {
		cfg := a.Cfg.Get()
		ex := &library.Executor{Cfg: cfg, Log: a.Log, DryRun: a.DryRun, Progress: report}
		r := ex.Clean(ctx, sel)
		verb := "supprimé(s)"
		if cfg.Cleanup.Quarantine {
			verb = "mis en quarantaine"
		}
		msg := fmt.Sprintf("%d élément(s) %s — %s%s", r.Done, verb, HumanBytes(r.Bytes), dryTag(r.DryRun))
		lvl := activity.Success
		if r.Errors > 0 {
			lvl = activity.Error
			msg += fmt.Sprintf(" · %d erreur(s)", r.Errors)
		}
		titles := make([]string, 0, len(sel))
		for _, s := range sel {
			titles = append(titles, s.Title)
		}
		a.Act.Add(lvl, "cleanup", msg, map[string]any{"errors": r.Samples, "items": limit(dedupe(titles), 30)})
		if len(r.Touched) > 0 && !a.DryRun {
			ix, _ := a.Snapshot()
			if ix2, err := a.scanner(cfg, report).Partial(ctx, ix, r.Touched); err == nil {
				a.setIndex(ix2)
				_ = library.SaveIndex(cfg.ConfigDir, ix2)
			}
		}
		if r.Errors > 0 && r.Done == 0 {
			return msg, errors.New(strings.Join(r.Samples, " ; "))
		}
		return msg, nil
	})
}

// StartSeriesCheck runs the series orphan detection.
func (a *App) StartSeriesCheck(trigger string) error {
	return a.Jobs.Start("series", "Vérification des séries", func(ctx context.Context, report func(string, int, int)) (string, error) {
		report("Séries", 0, 0)
		return a.SeriesCheck(ctx, trigger), nil
	})
}

// SeriesCheck runs the series detection synchronously.
func (a *App) SeriesCheck(ctx context.Context, trigger string) string {
	cfg := a.Cfg.Get()
	rep := library.DetectSeries(ctx, cfg, a.Sonarr(cfg), a.Ignore.Load().Series)
	a.mu.Lock()
	a.series, a.seriesAt = rep, time.Now()
	a.mu.Unlock()
	msg := fmt.Sprintf("Séries : %d dossier(s) vérifié(s), %d orpheline(s)", rep.Checked, len(rep.Issues))
	lvl := activity.Info
	if len(rep.Issues) > 0 {
		lvl = activity.Warning
	}
	if rep.Warning != "" {
		a.Act.Add(activity.Warning, "series", rep.Warning, nil)
	}
	a.Act.Add(lvl, "series", msg, map[string]any{"trigger": trigger})
	return msg
}

// StartSeriesClean removes selected orphan series folders.
func (a *App) StartSeriesClean(ids []string) error {
	rep, _ := a.Series()
	want := map[string]bool{}
	for _, id := range ids {
		want[id] = true
	}
	var sel []library.SeriesIssue
	for _, s := range rep.Issues {
		if want[s.ID] {
			sel = append(sel, s)
		}
	}
	if len(sel) == 0 {
		return errors.New("aucune série sélectionnée")
	}
	return a.Jobs.Start("series-clean", fmt.Sprintf("Suppression de %d série(s)", len(sel)), func(ctx context.Context, report func(string, int, int)) (string, error) {
		cfg := a.Cfg.Get()
		r := library.RemoveSeries(cfg, sel, a.DryRun)
		msg := fmt.Sprintf("%d série(s) supprimée(s) — %s%s", r.Done, HumanBytes(r.Bytes), dryTag(r.DryRun))
		lvl := activity.Success
		if r.Errors > 0 {
			lvl = activity.Error
		}
		a.Act.Add(lvl, "series", msg, map[string]any{"errors": r.Samples})
		a.SeriesCheck(ctx, "après suppression")
		return msg, nil
	})
}

// PurgeTrash removes expired quarantine batches.
func (a *App) PurgeTrash(all bool) (int, error) {
	cfg := a.Cfg.Get()
	days := cfg.Cleanup.QuarantineDays
	if all {
		days = 0
	}
	n, err := library.PurgeTrash(cfg.TrashDir(), days)
	if cfg.SeriesCheckRoot != "" {
		m, _ := library.PurgeTrash(cfgTrashSeries(cfg), days)
		n += m
	}
	if n > 0 {
		a.Act.Add(activity.Info, "cleanup", fmt.Sprintf("Quarantaine : %d lot(s) purgé(s)", n), nil)
	}
	return n, err
}

func cfgTrashSeries(cfg config.Config) string {
	return filepath.Join(cfg.SeriesCheckRoot, config.TrashDirName)
}

// ---- helpers ----

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func limit(s []string, n int) []string {
	if len(s) <= n {
		return s
	}
	return append(append([]string(nil), s[:n]...), fmt.Sprintf("… +%d", len(s)-n))
}

func dedupe(s []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, v := range s {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

func dryTag(dry bool) string {
	if dry {
		return " (simulation)"
	}
	return ""
}

// HumanBytes formats a size in French units.
func HumanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d o", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	v := float64(n) / float64(div)
	s := fmt.Sprintf("%.1f %co", v, "KMGTPE"[exp])
	return strings.Replace(s, ".", ",", 1)
}
