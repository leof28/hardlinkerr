// Package web serves the HTMX user interface, the SSE progress stream and webhooks.
package web

import (
	"bytes"
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/leof28/hardlinkerr/internal/app"
	"github.com/leof28/hardlinkerr/internal/config"
	"github.com/leof28/hardlinkerr/internal/jobs"
	"github.com/leof28/hardlinkerr/internal/library"
	"github.com/leof28/hardlinkerr/internal/scheduler"
	"github.com/leof28/hardlinkerr/internal/seerr"
	"github.com/leof28/hardlinkerr/internal/tracearr"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

// Server is the HTTP front-end.
type Server struct {
	app   *app.App
	sched *scheduler.Scheduler
	log   *slog.Logger
	tmpl  map[string]*template.Template
	boot  string // cache-busting token for static assets
}

// New parses templates and returns a server.
func New(a *app.App, sched *scheduler.Scheduler) (*Server, error) {
	s := &Server{app: a, sched: sched, log: a.Log, tmpl: map[string]*template.Template{}, boot: strconv.FormatInt(time.Now().Unix(), 36)}
	pages := []string{"dashboard", "library", "cleanup", "folders", "settings", "logs"}
	for _, p := range pages {
		t, err := template.New("layout.html").Funcs(funcs).ParseFS(templateFS, "templates/layout.html", "templates/partials.html", "templates/"+p+".html")
		if err != nil {
			return nil, fmt.Errorf("template %s: %w", p, err)
		}
		s.tmpl[p] = t
	}
	partials, err := template.New("partials.html").Funcs(funcs).ParseFS(templateFS, "templates/partials.html")
	if err != nil {
		return nil, err
	}
	s.tmpl["partials"] = partials
	return s, nil
}

// Handler returns the root handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(staticFS, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", cacheStatic(http.FileServerFS(static))))

	mux.HandleFunc("GET /{$}", s.dashboard)
	mux.HandleFunc("GET /library", s.library)
	mux.HandleFunc("GET /library/movie", s.movie)
	mux.HandleFunc("GET /cleanup", s.cleanup)
	mux.HandleFunc("GET /folders", s.folders)
	mux.HandleFunc("GET /settings", s.settings)
	mux.HandleFunc("GET /logs", s.logs)
	mux.HandleFunc("GET /events", s.events)
	mux.HandleFunc("GET /job", s.jobFragment)

	mux.HandleFunc("POST /actions/sync", s.ui(s.actSync))
	mux.HandleFunc("POST /actions/link", s.ui(s.actLink))
	mux.HandleFunc("POST /actions/cancel", s.ui(s.actCancel))
	mux.HandleFunc("POST /cleanup/apply", s.ui(s.actClean))
	mux.HandleFunc("POST /cleanup/ignore", s.ui(s.actIgnore))
	mux.HandleFunc("POST /cleanup/unignore", s.ui(s.actUnignore))
	mux.HandleFunc("POST /cleanup/series/check", s.ui(s.actSeriesCheck))
	mux.HandleFunc("POST /cleanup/series/apply", s.ui(s.actSeriesClean))
	mux.HandleFunc("POST /cleanup/trash/purge", s.ui(s.actPurge))
	mux.HandleFunc("POST /cleanup/mode", s.ui(s.actCleanupMode))
	mux.HandleFunc("POST /folders", s.ui(s.saveFolders))
	mux.HandleFunc("POST /settings", s.ui(s.saveSettings))
	mux.HandleFunc("POST /settings/test/{svc}", s.ui(s.testService))
	mux.HandleFunc("POST /logs/clear", s.ui(s.actClearLogs))

	mux.HandleFunc("POST /api/webhook/radarr", s.webhookRadarr)
	mux.HandleFunc("POST /api/webhook/jellyfin", s.webhookJellyfin)
	mux.HandleFunc("GET /api/health", s.health)
	mux.HandleFunc("GET /api/stats", s.apiStats)

	return recoverer(s.log, securityHeaders(mux))
}

// ---------- middleware ----------

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "SAMEORIGIN")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' https: data:; style-src 'self' 'unsafe-inline'; script-src 'self'; connect-src 'self'")
		next.ServeHTTP(w, r)
	})
}

func recoverer(log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				log.Error("panic", "err", v, "path", r.URL.Path, "stack", string(debug.Stack()))
				http.Error(w, "erreur interne", 500)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func cacheStatic(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=86400")
		next.ServeHTTP(w, r)
	})
}

// ui protects state-changing UI endpoints against CSRF: browsers cannot send
// the HX-Request header cross-origin without a CORS preflight we never grant.
func (s *Server) ui(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("HX-Request") != "true" {
			http.Error(w, "requête refusée", http.StatusForbidden)
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "formulaire invalide", 400)
			return
		}
		h(w, r)
	}
}

// ---------- rendering ----------

type page struct {
	Title   string
	Nav     string
	Live    bool // refresh main content when a job finishes
	Job     jobs.Status
	DryRun  bool
	Version string
	Setup   []string // missing configuration hints
	Issues  int
	Boot    string // cache-busting token for static assets
	Data    any
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, name, title string, live bool, data any) {
	cfg := s.app.Cfg.Get()
	p := page{Boot: s.boot, Title: title, Nav: name, Live: live, Job: s.app.Jobs.Status(), DryRun: s.app.DryRun, Version: s.app.Version, Data: data}
	if !cfg.RadarrConfigured() {
		p.Setup = append(p.Setup, "Radarr")
	}
	if len(cfg.EnabledMappings(config.KindGenre))+len(cfg.EnabledMappings(config.KindStudio))+len(cfg.EnabledMappings(config.KindPlatform)) == 0 {
		p.Setup = append(p.Setup, "dossiers")
	}
	if _, plan := s.app.Snapshot(); plan != nil {
		p.Issues = len(plan.Issues)
	}
	var buf bytes.Buffer
	if err := s.tmpl[name].ExecuteTemplate(&buf, "layout.html", p); err != nil {
		s.log.Error("render", "page", name, "err", err)
		http.Error(w, "erreur de rendu : "+err.Error(), 500)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Vary", "HX-Request")
	_, _ = w.Write(buf.Bytes())
}

func (s *Server) partial(w http.ResponseWriter, name string, data any) {
	var buf bytes.Buffer
	if err := s.tmpl["partials"].ExecuteTemplate(&buf, name, data); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(buf.Bytes())
}

// toast sends a notification to the UI via the HX-Trigger header.
// Header values must be ASCII, so non-ASCII runes are \u-escaped.
func toast(w http.ResponseWriter, kind, text string) {
	b, _ := json.Marshal(map[string]any{"toast": map[string]string{"kind": kind, "text": text}})
	var sb strings.Builder
	for _, r := range string(b) {
		switch {
		case r < 0x80:
			sb.WriteRune(r)
		case r > 0xFFFF:
			r -= 0x10000
			fmt.Fprintf(&sb, "\\u%04x\\u%04x", 0xD800+(r>>10), 0xDC00+(r&0x3FF))
		default:
			fmt.Fprintf(&sb, "\\u%04x", r)
		}
	}
	w.Header().Set("HX-Trigger", sb.String())
}

func (s *Server) jobStarted(w http.ResponseWriter, err error, okText string) {
	if errors.Is(err, jobs.ErrBusy) {
		toast(w, "warn", "Une opération est déjà en cours, patientez qu'elle se termine.")
	} else if err != nil {
		toast(w, "error", err.Error())
	} else {
		toast(w, "info", okText)
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---------- SSE ----------

func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming non supporté", 500)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	ch, unsub := s.app.Jobs.Subscribe()
	defer unsub()

	send := func(event string, html string) {
		fmt.Fprintf(w, "event: %s\n", event)
		for _, line := range strings.Split(html, "\n") {
			fmt.Fprintf(w, "data: %s\n", line)
		}
		fmt.Fprint(w, "\n")
		fl.Flush()
	}
	render := func(st jobs.Status) string {
		var buf bytes.Buffer
		_ = s.tmpl["partials"].ExecuteTemplate(&buf, "job", st)
		return buf.String()
	}
	st := s.app.Jobs.Status()
	lastSeq := st.Seq
	send("job", render(st))
	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()
	throttle := time.NewTicker(200 * time.Millisecond)
	defer throttle.Stop()
	dirty := false
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ch:
			dirty = true
		case <-throttle.C:
			if !dirty {
				continue
			}
			dirty = false
			st := s.app.Jobs.Status()
			send("job", render(st))
			if st.Seq != lastSeq {
				lastSeq = st.Seq
				data, _ := json.Marshal(map[string]string{"err": st.Err, "summary": st.Summary})
				send("done", string(data))
			}
		case <-ping.C:
			fmt.Fprint(w, ": ping\n\n")
			fl.Flush()
		}
	}
}

func (s *Server) jobFragment(w http.ResponseWriter, r *http.Request) {
	s.partial(w, "job", s.app.Jobs.Status())
}

// ---------- dashboard ----------

type shelf struct {
	Folder  string
	Kinds   []string
	Movies  int
	Linked  int
	Pending int
	Posters []*library.MovieView
	Active  bool
}

type dashboardData struct {
	Index      *library.Index
	Plan       *library.Plan
	Shelves    []shelf
	Activity   any
	NextSync   time.Time
	AutoSync   bool
	Cleanup    config.CleanupConfig
	LastAuto   string
	TrashSize  int64
	TrashN     int
	WatchOn    bool
	WatchOK    bool
	Unwatched  int
	Abandoned  int
	ReqNotSeen int
}

func (s *Server) dashboard(w http.ResponseWriter, r *http.Request) {
	ix, plan := s.app.Snapshot()
	cfg := s.app.Cfg.Get()
	d := dashboardData{Index: ix, Plan: plan, Activity: s.app.Act.List("", "", 8), AutoSync: cfg.AutoSync.Enabled,
		Cleanup: cfg.Cleanup, LastAuto: s.app.LastAuto()}
	if s.sched != nil {
		d.NextSync = s.sched.Next("Synchronisation films")
	}
	if plan != nil {
		byFolder := map[string]*shelf{}
		for _, f := range plan.Stats.Folders {
			if !f.Active {
				continue
			}
			sh := &shelf{Folder: f.Folder, Kinds: f.Kinds, Movies: f.Movies, Linked: f.Linked, Active: f.Active}
			byFolder[f.Folder] = sh
		}
		for _, v := range plan.Views {
			for _, t := range v.Targets {
				sh := byFolder[t.Folder]
				if sh == nil {
					continue
				}
				if t.State != library.StateOK {
					sh.Pending++
				}
				if len(sh.Posters) < 14 && v.Poster != "" {
					sh.Posters = append(sh.Posters, v)
				}
			}
		}
		for _, f := range plan.Stats.Folders {
			if sh := byFolder[f.Folder]; sh != nil {
				d.Shelves = append(d.Shelves, *sh)
			}
		}
	}
	if ix != nil && (ix.WatchOK || ix.RequestsOK) && plan != nil {
		d.WatchOn = true
		d.WatchOK = ix.WatchOK
		for _, v := range plan.Views {
			for _, k := range watchKeys(v) {
				switch k {
				case "unwatched":
					d.Unwatched++
				case "abandoned":
					d.Abandoned++
				case "reqnotseen":
					d.ReqNotSeen++
				}
			}
		}
	}
	for _, b := range library.ListTrash(cfg.TrashDir()) {
		d.TrashN += b.Items
		d.TrashSize += b.Size
	}
	s.render(w, r, "dashboard", "Accueil", true, d)
}

// ---------- watch helpers ----------

// watchKeys returns the watch filters a movie matches: "unwatched", "abandoned", "reqnotseen".
func watchKeys(v *library.MovieView) []string {
	var out []string
	if w := v.Watch; w != nil {
		switch w.State() {
		case library.WatchNone:
			out = append(out, "unwatched")
		case library.WatchAbandoned:
			out = append(out, "abandoned")
		}
		if rs := w.RequesterState(); rs == library.WatchNone || rs == library.WatchAbandoned {
			out = append(out, "reqnotseen")
		}
	} else if len(v.WatchDates) == 0 {
		out = append(out, "unwatched")
	}
	return out
}

func hasKey(keys []string, k string) bool {
	for _, x := range keys {
		if x == k {
			return true
		}
	}
	return false
}

func playCount(m *library.Movie) int {
	if m.Watch != nil {
		return m.Watch.Plays
	}
	return len(m.WatchDates)
}

func lastPlay(m *library.Movie) int64 {
	if m.Watch != nil {
		return m.Watch.Last
	}
	return 0
}

// ---------- library ----------

type libraryData struct {
	Q, State, Folder, Sort string
	View                   string // "" (posters) or "list"
	Page, Pages, Total     int
	Rows                   []*library.MovieView
	Folders                []string
	Counts                 map[string]int
	Jelly                  bool
	Watch                  bool // Tracearr data available
	Requests               bool // Seerr data available
	HasPlan                bool
	PrevURL, NextURL       template.URL
}

const pageSize = 60

func (s *Server) library(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	d := libraryData{Q: strings.TrimSpace(q.Get("q")), State: q.Get("state"), Folder: q.Get("folder"), Sort: q.Get("sort"), View: q.Get("view"), Counts: map[string]int{}}
	if d.View != "list" {
		d.View = ""
	}
	d.Page, _ = strconv.Atoi(q.Get("page"))
	if d.Page < 1 {
		d.Page = 1
	}
	ix, plan := s.app.Snapshot()
	d.Jelly = ix != nil && ix.JellyOK
	d.Watch = ix != nil && ix.WatchOK
	d.Requests = ix != nil && ix.RequestsOK
	if plan != nil {
		d.HasPlan = true
		needle := library.NormalizeFolder(d.Q)
		var rows []*library.MovieView
		for _, v := range plan.Views {
			d.Counts["all"]++
			d.Counts[v.State]++
			if v.State == library.StatePartial || v.State == library.StateMissing {
				d.Counts["todo"]++
			}
			if v.Issues > 0 {
				d.Counts["issues"]++
			}
			for _, k := range watchKeys(v) {
				d.Counts[k]++
			}
			if d.Q != "" && !strings.Contains(library.NormalizeFolder(v.Title+" "+v.OriginalTitle+" "+v.SourceDir), needle) {
				continue
			}
			switch d.State {
			case "ok", "none":
				if v.State != d.State {
					continue
				}
			case "todo":
				if v.State != library.StatePartial && v.State != library.StateMissing {
					continue
				}
			case "issues":
				if v.Issues == 0 {
					continue
				}
			case "unwatched", "abandoned", "reqnotseen":
				if !hasKey(watchKeys(v), d.State) {
					continue
				}
			}
			if d.Folder != "" {
				found := false
				for _, t := range v.Targets {
					if t.Folder == d.Folder {
						found = true
						break
					}
				}
				if !found {
					continue
				}
			}
			rows = append(rows, v)
		}
		switch d.Sort {
		case "title":
			sort.SliceStable(rows, func(i, j int) bool { return strings.ToLower(rows[i].Title) < strings.ToLower(rows[j].Title) })
		case "size":
			sort.SliceStable(rows, func(i, j int) bool { return rows[i].Size > rows[j].Size })
		case "watched":
			sort.SliceStable(rows, func(i, j int) bool { return playCount(rows[i].Movie) > playCount(rows[j].Movie) })
		case "lastplay":
			sort.SliceStable(rows, func(i, j int) bool { return lastPlay(rows[i].Movie) > lastPlay(rows[j].Movie) })
		}
		for _, f := range plan.Stats.Folders {
			if f.Active {
				d.Folders = append(d.Folders, f.Folder)
			}
		}
		sort.Strings(d.Folders)
		d.Total = len(rows)
		d.Pages = (d.Total + pageSize - 1) / pageSize
		if d.Page > d.Pages && d.Pages > 0 {
			d.Page = d.Pages
		}
		start := (d.Page - 1) * pageSize
		end := start + pageSize
		if end > len(rows) {
			end = len(rows)
		}
		if start < end {
			d.Rows = rows[start:end]
		}
	}
	vals := url.Values{}
	for k, v := range map[string]string{"q": d.Q, "state": d.State, "folder": d.Folder, "sort": d.Sort, "view": d.View} {
		if v != "" {
			vals.Set(k, v)
		}
	}
	pageURL := func(n int) template.URL {
		v := url.Values{}
		for k, x := range vals {
			v[k] = x
		}
		v.Set("page", strconv.Itoa(n))
		return template.URL("/library?" + v.Encode())
	}
	if d.Page > 1 {
		d.PrevURL = pageURL(d.Page - 1)
	}
	if d.Page < d.Pages {
		d.NextURL = pageURL(d.Page + 1)
	}
	s.render(w, r, "library", "Bibliothèque", true, d)
}

type movieData struct {
	View    *library.MovieView
	Issues  []library.Issue
	Extra   []string // category folders holding this movie but not expected
	Pending int
	Source  string
	WatchOK bool
}

func (s *Server) movie(w http.ResponseWriter, r *http.Request) {
	key := r.URL.Query().Get("key")
	ix, plan := s.app.Snapshot()
	if plan == nil || plan.ByKey[key] == nil {
		http.Error(w, "film introuvable", 404)
		return
	}
	v := plan.ByKey[key]
	d := movieData{View: v, Source: filepath.Join(s.app.Cfg.Get().SourceRoot, v.SourceDir), WatchOK: ix.WatchOK}
	for _, iss := range plan.Issues {
		if iss.Movie == v.SourceDir || iss.Movie == v.Key {
			d.Issues = append(d.Issues, iss)
		}
	}
	for _, l := range plan.Links {
		if l.Movie == v.SourceDir {
			d.Pending++
		}
	}
	expected := map[string]bool{}
	for _, t := range v.Targets {
		expected[t.Folder] = true
	}
	for root, m := range ix.Targets {
		if _, ok := m[v.SourceDir]; ok && !expected[root] {
			d.Extra = append(d.Extra, root)
		}
	}
	sort.Strings(d.Extra)
	s.partial(w, "movie", d)
}

// ---------- actions ----------

func (s *Server) actSync(w http.ResponseWriter, r *http.Request) {
	mode := r.FormValue("mode")
	opt := app.SyncOptions{Trigger: "manuel", Link: true, Clean: true}
	text := "Synchronisation lancée"
	if mode == "analyze" {
		opt.Link, opt.Clean = false, false
		text = "Analyse lancée (aucune modification)"
	}
	s.jobStarted(w, s.app.StartSync(opt), text)
}

func (s *Server) actLink(w http.ResponseWriter, r *http.Request) {
	var keys []string
	if k := r.FormValue("key"); k != "" {
		keys = []string{k}
	}
	s.jobStarted(w, s.app.StartLink(keys), "Création des hardlinks lancée")
}

func (s *Server) actCancel(w http.ResponseWriter, r *http.Request) {
	s.app.Jobs.Cancel()
	toast(w, "info", "Annulation demandée")
	w.WriteHeader(http.StatusNoContent)
}

// ---------- cleanup ----------

type cleanupData struct {
	Tab       string
	Type      string
	Types     []typeCount
	Issues    []library.Issue
	Total     int
	TotalSize int64
	Cleanup   config.CleanupConfig
	LastAuto  string
	Ignored   []string
	IgnoredS  []string
	Trash     []library.TrashBatch
	TrashSize int64
	Series    library.SeriesReport
	SeriesAt  time.Time
	SeriesOn  bool
	HasPlan   bool
	Safety    string
	Groups    []issueGroup
	WatchOK   bool
}

// issueGroup gathers every cleanup item of one movie (e.g. the same film left
// in three genre folders) so it is reviewed and selected as a whole.
type issueGroup struct {
	Key     string
	Title   string
	Year    int
	Movie   *library.Movie // nil when Radarr no longer knows the film
	Issues  []library.Issue
	Size    int64
	LastRef bool
	Places  []string
}

// groupIssues groups issues by movie (soft-matched folder name), keeping the
// first-seen order of types, and attaches Radarr metadata when known.
func groupIssues(issues []library.Issue, ix *library.Index) []issueGroup {
	byNorm := map[string]*library.Movie{}
	if ix != nil {
		for k, m := range ix.Movies {
			byNorm[library.NormalizeFolder(k)] = m
		}
	}
	idx := map[string]int{}
	var out []issueGroup
	for _, iss := range issues {
		key := library.NormalizeFolder(iss.Movie)
		i, ok := idx[key]
		if !ok {
			i = len(out)
			idx[key] = i
			g := issueGroup{Key: key, Title: iss.Movie}
			if m := byNorm[key]; m != nil {
				g.Movie, g.Title, g.Year = m, m.Title, m.Year
			}
			out = append(out, g)
		}
		g := &out[i]
		g.Issues = append(g.Issues, iss)
		g.Size += iss.Size
		g.LastRef = g.LastRef || iss.LastRef
		place := iss.Place
		if !containsStr(g.Places, place) {
			g.Places = append(g.Places, place)
		}
	}
	sort.SliceStable(out, func(a, b int) bool {
		if out[a].Size != out[b].Size {
			return out[a].Size > out[b].Size
		}
		return strings.ToLower(out[a].Title) < strings.ToLower(out[b].Title)
	})
	return out
}

func containsStr(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

type typeCount struct {
	Type, Label, Help string
	Count             int
	Size              int64
}

func (s *Server) cleanup(w http.ResponseWriter, r *http.Request) {
	cfg := s.app.Cfg.Get()
	ix, plan := s.app.Snapshot()
	ign := s.app.Ignore.Load()
	d := cleanupData{Tab: r.URL.Query().Get("tab"), Type: r.URL.Query().Get("type"), Cleanup: cfg.Cleanup,
		LastAuto: s.app.LastAuto(), Ignored: ign.Movies, IgnoredS: ign.Series, SeriesOn: cfg.SeriesCheck.Enabled}
	if d.Tab != "series" {
		d.Tab = "movies"
	}
	d.Series, d.SeriesAt = s.app.Series()
	d.Trash = library.ListTrash(cfg.TrashDir())
	for _, b := range d.Trash {
		d.TrashSize += b.Size
	}
	if plan != nil {
		d.HasPlan = true
		counts := map[string]*typeCount{}
		for _, t := range library.IssueTypes {
			counts[t] = &typeCount{Type: t, Label: library.IssueLabel(t), Help: library.IssueHelp(t)}
		}
		for _, iss := range plan.Issues {
			c := counts[iss.Type]
			c.Count++
			c.Size += iss.Size
			if d.Type == "" || d.Type == iss.Type {
				d.Issues = append(d.Issues, iss)
				d.TotalSize += iss.Size
			}
		}
		for _, t := range library.IssueTypes {
			if counts[t].Count > 0 {
				d.Types = append(d.Types, *counts[t])
			}
		}
		d.Total = len(plan.Issues)
		d.Groups = groupIssues(d.Issues, ix)
		d.WatchOK = ix.WatchOK
		if err := library.SafetyCheck(ix, plan, cfg.Cleanup.SafetyPercent); err != nil && cfg.Cleanup.Mode == config.CleanupAuto {
			d.Safety = err.Error()
		}
	}
	s.render(w, r, "cleanup", "Nettoyage", true, d)
}

func (s *Server) actClean(w http.ResponseWriter, r *http.Request) {
	ids := r.Form["id"]
	if r.FormValue("all") == "1" {
		_, plan := s.app.Snapshot()
		ids = nil
		if plan != nil {
			typ := r.FormValue("type")
			for _, iss := range plan.Issues {
				if typ == "" || iss.Type == typ {
					ids = append(ids, iss.ID)
				}
			}
		}
	}
	s.jobStarted(w, s.app.StartClean(ids), fmt.Sprintf("Nettoyage de %d élément(s) lancé", len(ids)))
}

func (s *Server) actIgnore(w http.ResponseWriter, r *http.Request) {
	kind, name := r.FormValue("kind"), r.FormValue("name")
	if kind != "series" {
		kind = "movies"
	}
	if name == "" {
		http.Error(w, "nom manquant", 400)
		return
	}
	if _, err := s.app.Ignore.Add(kind, name); err != nil {
		toast(w, "error", err.Error())
		w.WriteHeader(500)
		return
	}
	s.app.Recompute()
	toast(w, "ok", "« "+name+" » sera ignoré lors des nettoyages")
	w.Header().Set("HX-Refresh", "true")
}

func (s *Server) actUnignore(w http.ResponseWriter, r *http.Request) {
	kind, name := r.FormValue("kind"), r.FormValue("name")
	if kind != "series" {
		kind = "movies"
	}
	_, _ = s.app.Ignore.Remove(kind, name)
	s.app.Recompute()
	toast(w, "ok", "« "+name+" » n'est plus ignoré")
	w.Header().Set("HX-Refresh", "true")
}

func (s *Server) actSeriesCheck(w http.ResponseWriter, r *http.Request) {
	s.jobStarted(w, s.app.StartSeriesCheck("manuel"), "Vérification des séries lancée")
}

func (s *Server) actSeriesClean(w http.ResponseWriter, r *http.Request) {
	s.jobStarted(w, s.app.StartSeriesClean(r.Form["id"]), "Suppression des séries lancée")
}

func (s *Server) actPurge(w http.ResponseWriter, r *http.Request) {
	n, err := s.app.PurgeTrash(r.FormValue("all") == "1")
	if err != nil {
		toast(w, "error", err.Error())
	} else {
		toast(w, "ok", fmt.Sprintf("%d lot(s) supprimé(s) définitivement", n))
	}
	w.Header().Set("HX-Refresh", "true")
}

func (s *Server) actCleanupMode(w http.ResponseWriter, r *http.Request) {
	mode := r.FormValue("mode")
	_, err := s.app.Cfg.Update(func(c *config.Config) { c.Cleanup.Mode = mode })
	if err != nil {
		toast(w, "error", err.Error())
		w.WriteHeader(400)
		return
	}
	s.app.ConfigChanged()
	if mode == config.CleanupAuto {
		toast(w, "ok", "Nettoyage automatique activé : il s'appliquera après chaque synchronisation")
	} else {
		toast(w, "ok", "Nettoyage manuel : rien ne sera supprimé sans votre validation")
	}
	w.Header().Set("HX-Refresh", "true")
}

// ---------- folders (category mappings) ----------

type mappingRow struct {
	Name    string
	Count   int
	Enabled bool
	Folder  string
	Linked  int
}

type foldersData struct {
	Kind      string
	KindOn    bool
	NeedsTMDB bool
	Rows      []mappingRow
	Counts    map[string]int
	Active    map[string]int
	HasPlan   bool
}

func (s *Server) folders(w http.ResponseWriter, r *http.Request) {
	kind := r.URL.Query().Get("kind")
	if kind != config.KindStudio && kind != config.KindPlatform {
		kind = config.KindGenre
	}
	cfg := s.app.Cfg.Get()
	_, plan := s.app.Snapshot()
	d := foldersData{Kind: kind, Counts: map[string]int{}, Active: map[string]int{}}
	switch kind {
	case config.KindGenre:
		d.KindOn = cfg.EnableGenres
	case config.KindStudio:
		d.KindOn = cfg.EnableStudios
	case config.KindPlatform:
		d.KindOn = cfg.EnablePlatforms
		d.NeedsTMDB = cfg.TMDBAPIKey == ""
	}
	seen := map[string]bool{}
	mapping := cfg.Mapping(kind)
	if plan != nil {
		d.HasPlan = true
		for name, n := range plan.Categories[kind] {
			e := mapping[name]
			folder := e.Folder
			if folder == "" {
				folder = name
			}
			d.Rows = append(d.Rows, mappingRow{Name: name, Count: n, Enabled: e.Enabled, Folder: folder})
			seen[name] = true
		}
		for _, k := range config.Kinds {
			d.Counts[k] = len(plan.Categories[k])
			d.Active[k] = len(cfg.EnabledMappings(k))
		}
	}
	for name, e := range mapping {
		if !seen[name] {
			d.Rows = append(d.Rows, mappingRow{Name: name, Enabled: e.Enabled, Folder: e.Folder})
		}
	}
	sort.Slice(d.Rows, func(i, j int) bool {
		if d.Rows[i].Enabled != d.Rows[j].Enabled {
			return d.Rows[i].Enabled
		}
		if d.Rows[i].Count != d.Rows[j].Count {
			return d.Rows[i].Count > d.Rows[j].Count
		}
		return d.Rows[i].Name < d.Rows[j].Name
	})
	s.render(w, r, "folders", "Dossiers", false, d)
}

func (s *Server) saveFolders(w http.ResponseWriter, r *http.Request) {
	kind := r.FormValue("kind")
	if kind != config.KindGenre && kind != config.KindStudio && kind != config.KindPlatform {
		http.Error(w, "type inconnu", 400)
		return
	}
	names := r.Form["name"]
	on := map[string]bool{}
	for _, v := range r.Form["on"] {
		on[v] = true
	}
	_, err := s.app.Cfg.Update(func(c *config.Config) {
		m := c.Mapping(kind)
		for i, name := range names {
			folder := strings.TrimSpace(r.FormValue("folder_" + strconv.Itoa(i)))
			if folder == "" {
				folder = name
			}
			e := config.MappingEntry{Enabled: on[strconv.Itoa(i)], Folder: folder}
			if !e.Enabled && folder == name {
				delete(m, name) // keep config tidy: unused default entries are not stored
				continue
			}
			m[name] = e
		}
		enabled := r.FormValue("kindOn") == "1"
		switch kind {
		case config.KindGenre:
			c.EnableGenres = enabled
		case config.KindStudio:
			c.EnableStudios = enabled
		case config.KindPlatform:
			c.EnablePlatforms = enabled
		}
	})
	if err != nil {
		toast(w, "error", err.Error())
		w.WriteHeader(400)
		return
	}
	s.app.ConfigChanged()
	_, plan := s.app.Snapshot()
	msg := "Dossiers enregistrés"
	if plan != nil {
		msg += fmt.Sprintf(" — %d hardlink(s) à créer, %d élément(s) à nettoyer", len(plan.Links), len(plan.Issues))
	}
	toast(w, "ok", msg)
	w.WriteHeader(http.StatusNoContent)
}

// ---------- settings ----------

type settingsData struct {
	C      config.Config
	Secret func(string) string
	Jobs   []scheduler.Job
	Path   string
}

func (s *Server) settings(w http.ResponseWriter, r *http.Request) {
	d := settingsData{C: s.app.Cfg.Get(), Secret: config.Mask, Path: s.app.Cfg.Path()}
	if s.sched != nil {
		d.Jobs = s.sched.Jobs()
	}
	s.render(w, r, "settings", "Paramètres", false, d)
}

func (s *Server) saveSettings(w http.ResponseWriter, r *http.Request) {
	f := r.FormValue
	b := func(k string) bool { return f(k) == "on" || f(k) == "1" }
	n := func(k string, def int) int {
		if v, err := strconv.Atoi(strings.TrimSpace(f(k))); err == nil {
			return v
		}
		return def
	}
	for _, k := range []string{"autoSyncCron", "seriesCron"} {
		if v := strings.TrimSpace(f(k)); v != "" {
			if err := scheduler.Validate(v); err != nil {
				toast(w, "error", "Expression cron invalide « "+v+" » : "+err.Error())
				w.WriteHeader(400)
				return
			}
		}
	}
	cfg, err := s.app.Cfg.Update(func(c *config.Config) {
		c.RadarrURL = f("radarrUrl")
		c.RadarrAPIKey = config.KeepSecret(f("radarrApiKey"), c.RadarrAPIKey)
		c.SonarrURL = f("sonarrUrl")
		c.SonarrAPIKey = config.KeepSecret(f("sonarrApiKey"), c.SonarrAPIKey)
		c.TMDBAPIKey = config.KeepSecret(f("tmdbApiKey"), c.TMDBAPIKey)
		c.TMDBCountry = f("tmdbCountry")
		c.TMDBCacheDays = n("tmdbCacheDays", 7)
		c.JellystatURL = f("jellystatUrl")
		c.JellystatAPIKey = config.KeepSecret(f("jellystatApiKey"), c.JellystatAPIKey)
		c.TracearrURL = f("tracearrUrl")
		c.TracearrAPIKey = config.KeepSecret(f("tracearrApiKey"), c.TracearrAPIKey)
		c.SeerrURL = f("seerrUrl")
		c.SeerrAPIKey = config.KeepSecret(f("seerrApiKey"), c.SeerrAPIKey)
		c.SourceRoot = strings.TrimSpace(f("sourceRoot"))
		c.MediaRoot = strings.TrimSpace(f("mediaRoot"))
		c.SeriesSourceRoot = strings.TrimSpace(f("seriesSourceRoot"))
		c.SeriesCheckRoot = strings.TrimSpace(f("seriesCheckRoot"))
		c.OwnerUser = strings.TrimSpace(f("ownerUser"))
		c.OwnerGroup = strings.TrimSpace(f("ownerGroup"))
		c.AutoSync.Enabled = b("autoSync")
		c.AutoSync.CronSchedule = strings.TrimSpace(f("autoSyncCron"))
		c.SeriesCheck.Enabled = b("seriesCheck")
		c.SeriesAutoCheck.Enabled = b("seriesAuto")
		c.SeriesAutoCheck.CronSchedule = strings.TrimSpace(f("seriesCron"))
		c.Cleanup.Mode = f("cleanupMode")
		c.Cleanup.Quarantine = b("quarantine")
		c.Cleanup.QuarantineDays = n("quarantineDays", 14)
		c.Cleanup.SafetyPercent = n("safetyPercent", 25)
		c.WebhookEnabled = b("webhookEnabled")
		c.WebhookSecret = config.KeepSecret(f("webhookSecret"), c.WebhookSecret)
		c.Workers = n("workers", 8)
	})
	if err != nil {
		toast(w, "error", err.Error())
		w.WriteHeader(400)
		return
	}
	if s.sched != nil {
		s.sched.Setup(cfg)
	}
	s.app.ConfigChanged()
	toast(w, "ok", "Paramètres enregistrés")
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) testService(w http.ResponseWriter, r *http.Request) {
	cfg := s.app.Cfg.Get()
	f := r.FormValue
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	var msg string
	var err error
	switch r.PathValue("svc") {
	case "radarr":
		cfg.RadarrURL, cfg.RadarrAPIKey = normalize(f("radarrUrl")), config.KeepSecret(f("radarrApiKey"), cfg.RadarrAPIKey)
		var v string
		if v, err = s.app.Radarr(cfg).Ping(ctx); err == nil {
			msg = "Radarr " + v
		}
	case "sonarr":
		cfg.SonarrURL, cfg.SonarrAPIKey = normalize(f("sonarrUrl")), config.KeepSecret(f("sonarrApiKey"), cfg.SonarrAPIKey)
		var v string
		if v, err = s.app.Sonarr(cfg).Ping(ctx); err == nil {
			msg = "Sonarr " + v
		}
	case "tmdb":
		key := config.KeepSecret(f("tmdbApiKey"), cfg.TMDBAPIKey)
		if err = s.app.TMDB.Ping(ctx, key); err == nil {
			msg = "Clé TMDB valide"
		}
	case "jellystat":
		cfg.JellystatURL, cfg.JellystatAPIKey = normalize(f("jellystatUrl")), config.KeepSecret(f("jellystatApiKey"), cfg.JellystatAPIKey)
		if err = newJelly(cfg).Ping(ctx); err == nil {
			msg = "Jellystat joignable"
		}
	case "tracearr":
		url, key := normalize(f("tracearrUrl")), config.KeepSecret(f("tracearrApiKey"), cfg.TracearrAPIKey)
		if err = tracearr.New(url, key).Ping(ctx); err == nil {
			msg = "Tracearr joignable"
		}
	case "seerr":
		url, key := normalize(f("seerrUrl")), config.KeepSecret(f("seerrApiKey"), cfg.SeerrAPIKey)
		var name string
		if name, err = seerr.New(url, key).Ping(ctx); err == nil {
			msg = name + " joignable"
		}
	default:
		http.Error(w, "service inconnu", 404)
		return
	}
	if err != nil {
		s.partial(w, "test", map[string]any{"OK": false, "Msg": err.Error()})
		return
	}
	s.partial(w, "test", map[string]any{"OK": true, "Msg": msg})
}

// ---------- logs ----------

type logsData struct {
	Level   string
	Entries any
}

func (s *Server) logs(w http.ResponseWriter, r *http.Request) {
	lvl := r.URL.Query().Get("level")
	s.render(w, r, "logs", "Journal", true, logsData{Level: lvl, Entries: s.app.Act.List(lvl, "", 300)})
}

func (s *Server) actClearLogs(w http.ResponseWriter, r *http.Request) {
	s.app.Act.Clear()
	toast(w, "ok", "Journal vidé")
	w.Header().Set("HX-Refresh", "true")
}

// ---------- webhooks & API ----------

func (s *Server) checkWebhook(w http.ResponseWriter, r *http.Request) bool {
	cfg := s.app.Cfg.Get()
	if !cfg.WebhookEnabled {
		writeJSON(w, 403, map[string]string{"error": "webhooks désactivés"})
		return false
	}
	if cfg.WebhookSecret != "" {
		got := r.Header.Get("X-Webhook-Secret")
		if got == "" {
			got = r.URL.Query().Get("secret")
		}
		if subtle.ConstantTimeCompare([]byte(got), []byte(cfg.WebhookSecret)) != 1 {
			writeJSON(w, 403, map[string]string{"error": "secret invalide"})
			return false
		}
	}
	return true
}

func (s *Server) webhookRadarr(w http.ResponseWriter, r *http.Request) {
	if !s.checkWebhook(w, r) {
		return
	}
	var p struct {
		EventType string `json:"eventType"`
		Movie     struct {
			Title      string `json:"title"`
			FolderPath string `json:"folderPath"`
		} `json:"movie"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&p)
	switch p.EventType {
	case "Test":
		writeJSON(w, 200, map[string]string{"status": "ok"})
		return
	case "Download", "Rename", "MovieFileDelete", "MovieDelete":
	default:
		writeJSON(w, 200, map[string]string{"status": "ignoré"})
		return
	}
	folder := filepath.Base(strings.ReplaceAll(p.Movie.FolderPath, `\`, "/"))
	s.app.Act.Add("info", "webhook", "Radarr : "+p.EventType+" — "+p.Movie.Title, nil)
	if folder == "" || folder == "." {
		writeJSON(w, 400, map[string]string{"error": "folderPath manquant"})
		return
	}
	// Give Radarr a few seconds to finish moving files.
	time.AfterFunc(5*time.Second, func() { s.app.QueueFolders(folder) })
	writeJSON(w, 202, map[string]string{"status": "planifié", "folder": folder})
}

func (s *Server) webhookJellyfin(w http.ResponseWriter, r *http.Request) {
	if !s.checkWebhook(w, r) {
		return
	}
	var p struct {
		NotificationType string `json:"NotificationType"`
		Item             struct {
			Name string `json:"Name"`
			Path string `json:"Path"`
		} `json:"Item"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&p)
	if p.NotificationType != "ItemAdded" && p.NotificationType != "MovieAdded" {
		writeJSON(w, 200, map[string]string{"status": "ignoré"})
		return
	}
	folder := filepath.Base(filepath.Dir(strings.ReplaceAll(p.Item.Path, `\`, "/")))
	s.app.Act.Add("info", "webhook", "Jellyfin : "+p.Item.Name, nil)
	time.AfterFunc(5*time.Second, func() { s.app.QueueFolders(folder) })
	writeJSON(w, 202, map[string]string{"status": "planifié", "folder": folder})
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	ix, _ := s.app.Snapshot()
	out := map[string]any{"status": "ok", "job": s.app.Jobs.Status().Running}
	if ix != nil {
		out["lastScan"] = ix.Scanned
	}
	writeJSON(w, 200, out)
}

func (s *Server) apiStats(w http.ResponseWriter, r *http.Request) {
	_, plan := s.app.Snapshot()
	if plan == nil {
		writeJSON(w, 200, map[string]any{})
		return
	}
	writeJSON(w, 200, plan.Stats)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
