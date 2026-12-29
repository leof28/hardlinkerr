package library

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/leof28/hardlinkerr/internal/config"
	"github.com/leof28/hardlinkerr/internal/fsx"
	"github.com/leof28/hardlinkerr/internal/jellystat"
	"github.com/leof28/hardlinkerr/internal/radarr"
	"github.com/leof28/hardlinkerr/internal/tmdb"
)

// WatchResult is what a WatchSource returns.
type WatchResult struct {
	ByTMDB     map[int]*WatchInfo
	WatchOK    bool
	RequestsOK bool
	Warnings   []string
}

// WatchSource provides watch history and requests (Tracearr + Seerr).
type WatchSource interface {
	Fetch(ctx context.Context, cfg config.Config) WatchResult
}

// ProgressFunc reports scan/apply progress.
type ProgressFunc func(phase string, done, total int)

// Scanner builds an Index from Radarr and the filesystem.
type Scanner struct {
	Cfg      config.Config
	Radarr   *radarr.Client
	TMDB     *tmdb.Client // may be nil
	Jelly    *jellystat.Client
	Watch    WatchSource // may be nil
	Log      *slog.Logger
	Progress ProgressFunc
}

func (s *Scanner) progress(phase string, done, total int) {
	if s.Progress != nil {
		s.Progress(phase, done, total)
	}
}

func (s *Scanner) workers() int {
	if s.Cfg.Workers > 0 {
		return s.Cfg.Workers
	}
	return 8
}

// Full scans everything.
func (s *Scanner) Full(ctx context.Context) (*Index, error) {
	return s.scan(ctx, nil, nil)
}

// Partial rescans only the given movie folders and merges them into prev.
func (s *Scanner) Partial(ctx context.Context, prev *Index, folders []string) (*Index, error) {
	if prev == nil || len(prev.Sources) == 0 {
		return s.Full(ctx)
	}
	return s.scan(ctx, prev, folders)
}

func (s *Scanner) scan(ctx context.Context, prev *Index, only []string) (*Index, error) {
	start := time.Now()
	cfg := s.Cfg
	if cfg.SourceRoot == "" || cfg.MediaRoot == "" {
		return nil, errors.New("dossier source / racine médias non configurés")
	}
	st, err := os.Stat(cfg.SourceRoot)
	if err != nil || !st.IsDir() {
		return nil, fmt.Errorf("dossier source inaccessible : %s", cfg.SourceRoot)
	}

	var ix *Index
	if prev != nil {
		ix = prev.Clone()
		ix.Warnings = nil
	} else {
		ix = NewIndex()
	}
	ix.SourceRoot, ix.MediaRoot = cfg.SourceRoot, cfg.MediaRoot
	var filesSeen atomic.Int64

	// 1. Radarr + Jellystat in parallel.
	s.progress("Radarr", 0, 0)
	var (
		movies   []radarr.Movie
		radErr   error
		history  map[string][]string
		jellyErr error
		watch    WatchResult
		wg       sync.WaitGroup
	)
	if s.Watch != nil && (cfg.TracearrConfigured() || cfg.SeerrConfigured()) {
		wg.Add(1)
		go func() { defer wg.Done(); watch = s.Watch.Fetch(ctx, cfg) }()
	}
	wg.Add(1)
	go func() { defer wg.Done(); movies, radErr = s.Radarr.Movies(ctx) }()
	if s.Jelly != nil && cfg.JellystatConfigured() {
		wg.Add(1)
		go func() { defer wg.Done(); history, jellyErr = s.Jelly.PlaybackHistory(ctx) }()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if radErr != nil {
		if prev == nil || len(prev.Movies) == 0 {
			return nil, fmt.Errorf("Radarr : %w", radErr)
		}
		ix.RadarrOK = false
		ix.Warnings = append(ix.Warnings, "Radarr injoignable, données précédentes utilisées : "+radErr.Error())
	} else {
		ix.RadarrOK = true
		ix.Movies = buildMovies(movies, history, prev)
		attachWatch(ix, watch, prev, cfg)
	}
	ix.Warnings = append(ix.Warnings, watch.Warnings...)
	ix.JellyOK = history != nil && jellyErr == nil
	if jellyErr != nil {
		ix.Warnings = append(ix.Warnings, "Jellystat : "+jellyErr.Error())
	}

	// 2. Source folders.
	var srcFolders []string
	if only == nil {
		srcFolders, err = listDirs(cfg.SourceRoot)
		if err != nil {
			return nil, err
		}
		ix.Sources = make(map[string]*Dir, len(srcFolders))
	} else {
		srcFolders = only
	}
	type res struct {
		name string
		dir  *Dir
	}
	var mu sync.Mutex
	done := atomic.Int64{}
	total := len(srcFolders)
	s.progress("Indexation source", 0, total)
	err = parallel(ctx, s.workers(), srcFolders, func(name string) {
		d, err := readDir(filepath.Join(cfg.SourceRoot, name))
		mu.Lock()
		if err != nil || d == nil {
			delete(ix.Sources, name)
		} else {
			d.Name = name
			ix.Sources[name] = d
			filesSeen.Add(int64(len(d.Files)))
		}
		mu.Unlock()
		s.progress("Indexation source", int(done.Add(1)), total)
	})
	if err != nil {
		return nil, err
	}

	// 3. Streaming platforms (TMDB), cached.
	if s.TMDB != nil && s.TMDB.Enabled() && cfg.EnablePlatforms && ix.RadarrOK {
		s.fetchPlatforms(ctx, ix, only)
	}

	// 4. Category folders.
	managed := cfg.ManagedFolders()
	roots := make([]string, 0, len(managed))
	for r := range managed {
		roots = append(roots, r)
	}
	sort.Strings(roots)
	for r := range ix.Targets {
		if _, ok := managed[r]; !ok {
			delete(ix.Targets, r)
		}
	}
	type job struct{ root, folder string }
	var jobs []job
	if only == nil {
		for _, r := range roots {
			ix.Targets[r] = map[string]*Dir{}
			names, err := listDirs(filepath.Join(cfg.MediaRoot, r))
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				ix.Warnings = append(ix.Warnings, fmt.Sprintf("Dossier %s illisible : %v", r, err))
			}
			for _, n := range names {
				jobs = append(jobs, job{r, n})
			}
		}
	} else {
		for _, r := range roots {
			if ix.Targets[r] == nil {
				ix.Targets[r] = map[string]*Dir{}
			}
			for _, n := range only {
				jobs = append(jobs, job{r, n})
				// Also refresh soft-matched names already known in that folder.
				nn := NormalizeFolder(n)
				for existing := range ix.Targets[r] {
					if existing != n && NormalizeFolder(existing) == nn {
						jobs = append(jobs, job{r, existing})
					}
				}
			}
		}
	}
	done.Store(0)
	total = len(jobs)
	s.progress("Indexation dossiers", 0, total)
	err = parallel(ctx, s.workers(), jobs, func(j job) {
		d, err := readDir(filepath.Join(cfg.MediaRoot, j.root, j.folder))
		mu.Lock()
		if err != nil || d == nil {
			delete(ix.Targets[j.root], j.folder)
		} else {
			d.Name = j.folder
			ix.Targets[j.root][j.folder] = d
			filesSeen.Add(int64(len(d.Files)))
		}
		mu.Unlock()
		s.progress("Indexation dossiers", int(done.Add(1)), total)
	})
	if err != nil {
		return nil, err
	}

	ix.Scanned = time.Now()
	ix.Duration = time.Since(start)
	ix.FilesSeen = int(filesSeen.Load())
	if s.TMDB != nil {
		_ = s.TMDB.Flush()
	}
	return ix, nil
}

func (s *Scanner) fetchPlatforms(ctx context.Context, ix *Index, only []string) {
	var todo []*Movie
	want := map[string]bool{}
	for _, n := range only {
		want[NormalizeFolder(n)] = true
	}
	for _, m := range ix.Movies {
		if !m.HasFile || m.TMDBID == 0 {
			continue
		}
		if p, ok, fresh := s.TMDB.Cached(m.TMDBID); ok {
			m.Platforms, m.PlatformsKnown = p, true
			if fresh {
				continue
			}
		}
		if only != nil && !want[NormalizeFolder(m.Key)] && m.PlatformsKnown {
			continue
		}
		todo = append(todo, m)
	}
	if len(todo) == 0 {
		return
	}
	var done atomic.Int64
	total := len(todo)
	s.progress("Plateformes TMDB", 0, total)
	var failed atomic.Int64
	_ = parallel(ctx, 6, todo, func(m *Movie) {
		p, err := s.TMDB.WatchProviders(ctx, m.TMDBID)
		if err != nil {
			failed.Add(1)
		} else {
			m.Platforms, m.PlatformsKnown = p, true
		}
		s.progress("Plateformes TMDB", int(done.Add(1)), total)
	})
	if n := failed.Load(); n > 0 {
		ix.Warnings = append(ix.Warnings, fmt.Sprintf("TMDB : %d film(s) sans réponse, plateformes inconnues", n))
	}
}

// attachWatch sets Movie.Watch; when both sources failed, previous data is kept.
func attachWatch(ix *Index, w WatchResult, prev *Index, cfg config.Config) {
	ix.WatchOK, ix.RequestsOK = w.WatchOK, w.RequestsOK
	if !cfg.TracearrConfigured() && !cfg.SeerrConfigured() {
		return
	}
	keepPrev := !w.WatchOK && !w.RequestsOK
	if keepPrev && prev != nil {
		ix.WatchOK, ix.RequestsOK = prev.WatchOK, prev.RequestsOK
	}
	for k, m := range ix.Movies {
		if keepPrev {
			if prev != nil && prev.Movies[k] != nil {
				m.Watch = prev.Movies[k].Watch
			}
			continue
		}
		if m.TMDBID != 0 {
			m.Watch = w.ByTMDB[m.TMDBID]
		}
		if m.Watch == nil && w.WatchOK {
			m.Watch = &WatchInfo{} // known: never watched
		}
	}
}

var yearSuffix = regexp.MustCompile(`\s*\(\d{4}\)$`)

func buildMovies(list []radarr.Movie, history map[string][]string, prev *Index) map[string]*Movie {
	out := make(map[string]*Movie, len(list))
	for _, rm := range list {
		key := rm.FolderName()
		if key == "" || key == "." {
			continue
		}
		m := &Movie{
			Key: key, RadarrID: rm.ID, Title: rm.Title, OriginalTitle: rm.OriginalTitle, Year: rm.Year,
			TMDBID: rm.TMDBID, Genres: rm.GenreNames(), Studio: strings.TrimSpace(rm.Studio),
			Poster: rm.PosterURL(), Added: rm.Added, HasFile: rm.HasFile, Official: rm.OfficialFileName(),
		}
		if prev != nil {
			if old := prev.Movies[key]; old != nil && old.TMDBID == m.TMDBID {
				m.Platforms, m.PlatformsKnown = old.Platforms, old.PlatformsKnown
				if history == nil {
					m.WatchDates = old.WatchDates
				}
			}
		}
		if history != nil {
			m.WatchDates = lookupHistory(history, rm.Title, rm.OriginalTitle)
		}
		out[key] = m
	}
	return out
}

func lookupHistory(h map[string][]string, titles ...string) []string {
	for _, t := range titles {
		if t == "" {
			continue
		}
		for _, k := range []string{strings.ToLower(t), strings.ToLower(strings.TrimSpace(yearSuffix.ReplaceAllString(t, "")))} {
			if v, ok := h[k]; ok && len(v) > 0 {
				dates := append([]string(nil), v...)
				sort.Sort(sort.Reverse(sort.StringSlice(dates)))
				if len(dates) > 20 {
					dates = dates[:20]
				}
				return dates
			}
		}
	}
	return nil
}

// listDirs returns visible subdirectory names.
func listDirs(path string) ([]string, error) {
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") && !strings.HasPrefix(e.Name(), "@") {
			out = append(out, e.Name())
		}
	}
	return out, nil
}

// readDir indexes the linkable files of one movie folder (one lstat per file).
func readDir(path string) (*Dir, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return nil, nil
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	d := &Dir{Mod: st.ModTime().Unix(), Files: make([]File, 0, len(entries))}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".hlk-tmp") || (e.Type().IsRegular() && isJunk(e.Name())) {
			continue
		}
		if !e.Type().IsRegular() || !isLinkable(e.Name()) {
			d.Other++
			continue
		}
		info, err := fsx.FromDirEntry(path, e)
		if err != nil {
			continue
		}
		d.Files = append(d.Files, File{Name: e.Name(), Size: info.Size, ID: info.ID, Nlink: info.Nlink})
		if info.ModUnix > d.Mod {
			d.Mod = info.ModUnix
		}
	}
	return d, nil
}

// parallel runs fn over items with n workers; stops early on context cancel.
func parallel[T any](ctx context.Context, n int, items []T, fn func(T)) error {
	if n < 1 {
		n = 1
	}
	if n > len(items) {
		n = len(items)
	}
	ch := make(chan T)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for it := range ch {
				fn(it)
			}
		}()
	}
	var err error
loop:
	for _, it := range items {
		select {
		case <-ctx.Done():
			err = ctx.Err()
			break loop
		case ch <- it:
		}
	}
	close(ch)
	wg.Wait()
	return err
}
