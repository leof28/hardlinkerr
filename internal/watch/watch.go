// Package watch combines Tracearr watch history and Seerr requests into a
// per-movie summary (who watched, how far, and whether the requester did).
package watch

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/leof28/hardlinkerr/internal/config"
	"github.com/leof28/hardlinkerr/internal/library"
	"github.com/leof28/hardlinkerr/internal/seerr"
	"github.com/leof28/hardlinkerr/internal/tracearr"
)

const (
	fullEvery = 24 * time.Hour // full history reload (fixes plays resumed across fetch windows)
	overlap   = 48 * time.Hour // incremental fetch re-reads this much past history
	recentMax = 12
)

type cacheFile struct {
	Plays     map[string]tracearr.Play `json:"plays"`
	LastFull  int64                    `json:"lastFull"`
	LastFetch int64                    `json:"lastFetch"`
	Server    string                   `json:"server"` // URL the cache belongs to
}

// Provider fetches and caches watch data. Safe for concurrent use.
type Provider struct {
	path string
	mu   sync.Mutex
	c    cacheFile
}

// New creates a provider whose cache lives in configDir/watch_cache.json.
func New(configDir string) *Provider {
	p := &Provider{path: filepath.Join(configDir, "watch_cache.json")}
	if data, err := os.ReadFile(p.path); err == nil {
		_ = json.Unmarshal(data, &p.c)
	}
	if p.c.Plays == nil {
		p.c.Plays = map[string]tracearr.Play{}
	}
	return p
}

// Fetch implements library.WatchSource.
func (p *Provider) Fetch(ctx context.Context, cfg config.Config) library.WatchResult {
	res := library.WatchResult{ByTMDB: map[int]*library.WatchInfo{}}
	var (
		wg       sync.WaitGroup
		plays    []tracearr.Play
		ids      []tracearr.Identity
		requests []seerr.Request
		tErr     error
		sErr     error
	)
	if cfg.TracearrConfigured() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			plays, ids, tErr = p.tracearr(ctx, cfg)
		}()
	}
	if cfg.SeerrConfigured() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			requests, sErr = seerr.New(cfg.SeerrURL, cfg.SeerrAPIKey).MovieRequests(ctx)
		}()
	}
	wg.Wait()
	if cfg.TracearrConfigured() {
		if tErr != nil {
			res.Warnings = append(res.Warnings, "Tracearr : "+tErr.Error())
		}
		res.WatchOK = plays != nil
	}
	if cfg.SeerrConfigured() {
		if sErr != nil {
			res.Warnings = append(res.Warnings, "Jellyseerr : "+sErr.Error())
		}
		res.RequestsOK = sErr == nil
	}
	res.ByTMDB = Aggregate(plays, ids, requests)
	return res
}

// tracearr returns all cached movie plays after refreshing them (full or incremental).
func (p *Provider) tracearr(ctx context.Context, cfg config.Config) ([]tracearr.Play, []tracearr.Identity, error) {
	cl := tracearr.New(cfg.TracearrURL, cfg.TracearrAPIKey)
	ids, idErr := cl.Users(ctx)

	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	full := p.c.Server != cfg.TracearrURL || len(p.c.Plays) == 0 || now.Sub(time.Unix(p.c.LastFull, 0)) > fullEvery
	var since time.Time
	if !full {
		since = time.Unix(p.c.LastFetch, 0).Add(-overlap)
	}
	fresh, err := cl.MovieHistory(ctx, since)
	if err == nil {
		if full {
			p.c.Plays = make(map[string]tracearr.Play, len(fresh))
			p.c.LastFull = now.Unix()
		}
		for _, pl := range fresh {
			p.c.Plays[pl.ID] = merge(p.c.Plays[pl.ID], pl)
		}
		p.c.LastFetch, p.c.Server = now.Unix(), cfg.TracearrURL
		p.save()
	}
	out := make([]tracearr.Play, 0, len(p.c.Plays))
	for _, pl := range p.c.Plays {
		out = append(out, pl)
	}
	if err == nil {
		err = idErr
	}
	if len(out) == 0 && err != nil {
		return nil, ids, err
	}
	return out, ids, err
}

// merge combines a cached play with a refetched one. A windowed refetch only
// sums the segments inside the window, so durations and progress keep their max.
func merge(old, nw tracearr.Play) tracearr.Play {
	if old.ID == "" {
		return nw
	}
	if old.DurationMs > nw.DurationMs {
		nw.DurationMs = old.DurationMs
	}
	if old.Percent > nw.Percent {
		nw.Percent, nw.ProgressMs = old.Percent, old.ProgressMs
	}
	if old.StartedAt != "" && old.StartedAt < nw.StartedAt {
		nw.StartedAt = old.StartedAt
	}
	nw.Watched = nw.Watched || old.Watched
	return nw
}

func (p *Provider) save() {
	data, err := json.Marshal(p.c)
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(p.path), 0o755)
	tmp := p.path + ".tmp"
	if os.WriteFile(tmp, data, 0o644) == nil {
		_ = os.Rename(tmp, p.path)
	}
}

// Aggregate builds per-movie summaries keyed by TMDB id. Pure function.
func Aggregate(plays []tracearr.Play, ids []tracearr.Identity, requests []seerr.Request) map[int]*library.WatchInfo {
	out := map[int]*library.WatchInfo{}
	names := map[string]string{}
	for _, id := range ids {
		names[id.ID] = id.DisplayName()
	}
	get := func(tmdb int) *library.WatchInfo {
		w := out[tmdb]
		if w == nil {
			w = &library.WatchInfo{}
			out[tmdb] = w
		}
		return w
	}

	// Plays, newest first so per-viewer device = latest.
	sort.Slice(plays, func(i, j int) bool { return plays[i].StartedAt > plays[j].StartedAt })
	viewerIdx := map[int]map[string]int{}
	for _, pl := range plays {
		if pl.TMDBID == 0 || (pl.MediaType != "" && pl.MediaType != "movie") {
			continue
		}
		tmdb := int(pl.TMDBID)
		w := get(tmdb)
		start := unix(pl.StartedAt)
		last := unix(pl.StoppedAt)
		if last == 0 {
			last = start
		}
		name := names[pl.User.ID]
		if name == "" {
			name = pl.User.Username
		}
		if name == "" {
			name = "Inconnu"
		}
		w.Plays++
		w.WatchMs += int64(pl.DurationMs)
		if pl.Watched {
			w.Completed++
			if last > w.LastSeen {
				w.LastSeen = last
			}
		}
		if last > w.Last {
			w.Last = last
		}
		if len(w.Recent) < recentMax {
			w.Recent = append(w.Recent, library.PlayBrief{Name: name, Start: start, WatchMs: int64(pl.DurationMs),
				Percent: float64(pl.Percent), Watched: pl.Watched, Device: device(pl)})
		}
		if viewerIdx[tmdb] == nil {
			viewerIdx[tmdb] = map[string]int{}
		}
		key := pl.User.ID
		if key == "" {
			key = "name:" + name
		}
		i, ok := viewerIdx[tmdb][key]
		if !ok {
			i = len(w.Viewers)
			viewerIdx[tmdb][key] = i
			w.Viewers = append(w.Viewers, library.Viewer{UserID: pl.User.ID, Name: name, Device: device(pl)})
		}
		v := &w.Viewers[i]
		v.Plays++
		v.WatchMs += int64(pl.DurationMs)
		v.Watched = v.Watched || pl.Watched
		pct := float64(pl.Percent)
		if pl.Watched && pct == 0 {
			pct = 100
		}
		if pct > v.Percent {
			v.Percent = pct
		}
		if last > v.Last {
			v.Last = last
		}
	}

	// Requests: keep the earliest non-declined request per movie.
	sort.Slice(requests, func(i, j int) bool { return requests[i].CreatedAt < requests[j].CreatedAt })
	for _, r := range requests {
		if r.Media.TMDBID == 0 || r.Status == 3 {
			continue
		}
		w := get(r.Media.TMDBID)
		if w.Requester != nil {
			continue
		}
		req := &library.Requester{Name: r.RequestedBy.Name(), At: unix(r.CreatedAt)}
		if id := matchIdentity(r.RequestedBy, ids); id != nil {
			req.UserID, req.Matched = id.ID, true
			req.Name = id.DisplayName()
		} else if len(ids) == 0 {
			req.Matched = false
		}
		w.Requester = req
	}
	return out
}

// matchIdentity links a Seerr user to a Tracearr identity: Jellyfin user id
// first (stable), then any username/email in common.
func matchIdentity(u seerr.User, ids []tracearr.Identity) *tracearr.Identity {
	if g := normGUID(u.JellyfinUserID); g != "" {
		for i := range ids {
			for _, a := range ids[i].Accounts {
				if normGUID(a.ExternalUserID) == g {
					return &ids[i]
				}
			}
		}
	}
	want := map[string]bool{}
	for _, s := range []string{u.JellyfinUsername, u.Username, u.DisplayName, u.PlexUsername, u.Email} {
		if s = strings.ToLower(strings.TrimSpace(s)); s != "" {
			want[s] = true
		}
	}
	for i := range ids {
		cands := []string{ids[i].Username, ids[i].IdentityName, ids[i].Email}
		for _, a := range ids[i].Accounts {
			cands = append(cands, a.Username)
		}
		for _, c := range cands {
			if c = strings.ToLower(strings.TrimSpace(c)); c != "" && want[c] {
				return &ids[i]
			}
		}
	}
	return nil
}

func normGUID(s string) string {
	return strings.ToLower(strings.ReplaceAll(strings.TrimSpace(s), "-", ""))
}

func device(p tracearr.Play) string {
	switch {
	case p.Device != "" && p.Player != "" && !strings.EqualFold(p.Device, p.Player):
		return p.Device + " (" + p.Player + ")"
	case p.Device != "":
		return p.Device
	case p.Player != "":
		return p.Player
	}
	return p.Platform
}

func unix(s string) int64 {
	if s == "" {
		return 0
	}
	for _, l := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05.000Z"} {
		if t, err := time.Parse(l, s); err == nil {
			return t.Unix()
		}
	}
	return 0
}
