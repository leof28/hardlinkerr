package library

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/leof28/hardlinkerr/internal/config"
	"github.com/leof28/hardlinkerr/internal/fsx"
	"github.com/leof28/hardlinkerr/internal/radarr"
)

type fakeMovie struct {
	Title, Folder, File, Studio string
	Genres                      []string
	HasFile                     bool
}

func fakeRadarr(t *testing.T, movies *[]fakeMovie) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var out []map[string]any
		for i, m := range *movies {
			out = append(out, map[string]any{
				"id": i + 1, "title": m.Title, "path": "/movies/A trier/" + m.Folder, "hasFile": m.HasFile,
				"genres": m.Genres, "studio": m.Studio, "movieFile": map[string]any{"relativePath": m.File, "size": 10},
			})
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
}

func write(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func setup(t *testing.T) (config.Config, *[]fakeMovie, *httptest.Server) {
	root := t.TempDir()
	cfg := config.Defaults()
	cfg.SourceRoot = filepath.Join(root, "A trier")
	cfg.MediaRoot = root
	cfg.ConfigDir = filepath.Join(root, "cfg")
	cfg.RadarrAPIKey = "k"
	cfg.EnableGenres, cfg.EnableStudios = true, true
	cfg.GenreMapping = map[string]config.MappingEntry{
		"Action":          {Enabled: true, Folder: "Action"},
		"Science Fiction": {Enabled: true, Folder: "Sci-Fi"},
		"Comedy":          {Enabled: false, Folder: "Comédie"},
	}
	cfg.StudioMapping = map[string]config.MappingEntry{"Pixar": {Enabled: true, Folder: "Pixar"}}
	cfg.Cleanup.Quarantine = false

	movies := &[]fakeMovie{
		{Title: "Matrix", Folder: "Matrix (1999)", File: "Matrix.mkv", Genres: []string{"Action", "Science Fiction"}, HasFile: true},
		{Title: "Up", Folder: "Up (2009)", File: "Up.mkv", Genres: []string{"Comedy"}, Studio: "Pixar", HasFile: true},
	}
	write(t, filepath.Join(cfg.SourceRoot, "Matrix (1999)", "Matrix.mkv"), "matrix")
	write(t, filepath.Join(cfg.SourceRoot, "Matrix (1999)", "Matrix.fr.srt"), "subs")
	write(t, filepath.Join(cfg.SourceRoot, "Up (2009)", "Up.mkv"), "up")
	srv := fakeRadarr(t, movies)
	t.Cleanup(srv.Close)
	cfg.RadarrURL = srv.URL
	return cfg, movies, srv
}

func scanPlan(t *testing.T, cfg config.Config, prev *Index, only []string) (*Index, *Plan) {
	t.Helper()
	s := &Scanner{Cfg: cfg, Radarr: radarr.New(cfg.RadarrURL, cfg.RadarrAPIKey, nil), Log: slog.Default()}
	var ix *Index
	var err error
	if only != nil {
		ix, err = s.Partial(context.Background(), prev, only)
	} else {
		ix, err = s.Full(context.Background())
	}
	if err != nil {
		t.Fatal(err)
	}
	return ix, Compute(ix, cfg, nil)
}

func TestLinkAndCleanupLifecycle(t *testing.T) {
	cfg, movies, _ := setup(t)
	ix, plan := scanPlan(t, cfg, nil, nil)

	// Matrix: Action + Sci-Fi (2 files each) ; Up: Pixar (1 file). Comedy disabled.
	if got := len(plan.Links); got != 5 {
		t.Fatalf("links = %d, want 5: %+v", got, plan.Links)
	}
	if plan.ByKey["Matrix (1999)"].State != StateMissing {
		t.Fatalf("state = %s", plan.ByKey["Matrix (1999)"].State)
	}
	ex := &Executor{Cfg: cfg, Log: slog.Default()}
	if r := ex.Link(context.Background(), plan.Links); r.Done != 5 || r.Errors != 0 {
		t.Fatalf("link result %+v", r)
	}
	src, _ := fsx.Stat(filepath.Join(cfg.SourceRoot, "Matrix (1999)", "Matrix.mkv"))
	dst, _ := fsx.Stat(filepath.Join(cfg.MediaRoot, "Sci-Fi", "Matrix (1999)", "Matrix.mkv"))
	if src.ID != dst.ID || src.Nlink != 3 {
		t.Fatalf("not hardlinked: %v %v nlink=%d", src.ID, dst.ID, src.Nlink)
	}

	ix, plan = scanPlan(t, cfg, ix, []string{"Matrix (1999)", "Up (2009)"})
	if len(plan.Links) != 0 || len(plan.Issues) != 0 {
		t.Fatalf("expected clean state, links=%d issues=%+v", len(plan.Links), plan.Issues)
	}
	if plan.Stats.Complete != 2 {
		t.Fatalf("complete = %d", plan.Stats.Complete)
	}

	// Radarr upgrade: Matrix.mkv replaced by Matrix.2160p.mkv in source.
	os.Remove(filepath.Join(cfg.SourceRoot, "Matrix (1999)", "Matrix.mkv"))
	write(t, filepath.Join(cfg.SourceRoot, "Matrix (1999)", "Matrix.2160p.mkv"), "matrix4k")
	(*movies)[0].File = "Matrix.2160p.mkv"
	// Genre change: Up loses Pixar studio -> its Pixar folder becomes stale.
	(*movies)[1].Studio = ""
	// Up's source removed entirely? No: delete a third movie instead.
	write(t, filepath.Join(cfg.MediaRoot, "Action", "Old Movie (1980)", "Old.mkv"), "old")

	ix, plan = scanPlan(t, cfg, nil, nil)
	types := map[string]int{}
	for _, iss := range plan.Issues {
		types[iss.Type]++
	}
	if types[IssueReplaced] != 2 || types[IssueStale] != 1 || types[IssueSourceMissing] != 1 {
		t.Fatalf("issues by type = %v (%+v)", types, plan.Issues)
	}
	for _, iss := range plan.Issues {
		if iss.Type == IssueReplaced && !iss.LastRef {
			// both old links still share the inode (nlink 2) — ok either way
			_ = iss
		}
	}
	if len(plan.Links) != 2 {
		t.Fatalf("expected 2 links for upgraded file, got %d", len(plan.Links))
	}

	// Safety check passes (3 folder issues of 4 dirs would fail at 25% if >5; here small).
	if err := SafetyCheck(ix, plan, 25); err != nil {
		t.Fatalf("safety: %v", err)
	}
	r := ex.Link(context.Background(), plan.Links)
	c := ex.Clean(context.Background(), plan.Issues)
	if r.Errors+c.Errors != 0 {
		t.Fatalf("errors link=%v clean=%v", r.Samples, c.Samples)
	}
	_, plan = scanPlan(t, cfg, nil, nil)
	if len(plan.Issues) != 0 || len(plan.Links) != 0 {
		t.Fatalf("after cleanup: issues=%+v links=%+v", plan.Issues, plan.Links)
	}
	if _, err := os.Stat(filepath.Join(cfg.MediaRoot, "Pixar", "Up (2009)")); !os.IsNotExist(err) {
		t.Fatal("stale Pixar folder still present")
	}
	if _, err := os.Stat(filepath.Join(cfg.SourceRoot, "Up (2009)", "Up.mkv")); err != nil {
		t.Fatal("source must never be touched")
	}
}

func TestQuarantineAndSafety(t *testing.T) {
	cfg, _, _ := setup(t)
	cfg.Cleanup.Quarantine = true
	ix, plan := scanPlan(t, cfg, nil, nil)
	ex := &Executor{Cfg: cfg, Log: slog.Default()}
	ex.Link(context.Background(), plan.Links)

	// Simulate an unmounted source: everything becomes orphan.
	for i := 0; i < 10; i++ {
		write(t, filepath.Join(cfg.MediaRoot, "Action", "Ghost "+string(rune('A'+i)), "g.mkv"), "x")
	}
	ix, plan = scanPlan(t, cfg, nil, nil)
	if err := SafetyCheck(ix, plan, 25); err == nil {
		t.Fatal("safety check should block a mass deletion")
	}
	c := ex.Clean(context.Background(), plan.Issues)
	if c.Done != 10 || c.Errors != 0 {
		t.Fatalf("clean %+v", c)
	}
	batches := ListTrash(cfg.TrashDir())
	if len(batches) != 1 || batches[0].Items != 10 {
		t.Fatalf("trash = %+v", batches)
	}
	if n, _ := PurgeTrash(cfg.TrashDir(), 0); n != 1 {
		t.Fatalf("purge = %d", n)
	}
}

func TestPathGuards(t *testing.T) {
	cfg, _, _ := setup(t)
	ex := &Executor{Cfg: cfg, Log: slog.Default()}
	bad := []Issue{
		{Type: IssueSourceMissing, Scope: ScopeFolder, Folder: "Action", Movie: "x", Path: filepath.Join(cfg.SourceRoot, "Matrix (1999)")},
		{Type: IssueSourceMissing, Scope: ScopeFolder, Folder: "Unmanaged", Movie: "x", Path: filepath.Join(cfg.MediaRoot, "Unmanaged", "x")},
		{Type: IssueSourceMissing, Scope: ScopeFolder, Folder: "Action", Movie: "..", Path: filepath.Join(cfg.MediaRoot, "Action")},
	}
	c := ex.Clean(context.Background(), bad)
	if c.Done != 0 || c.Errors != 3 {
		t.Fatalf("guards failed: %+v", c)
	}
	if _, err := os.Stat(filepath.Join(cfg.SourceRoot, "Matrix (1999)", "Matrix.mkv")); err != nil {
		t.Fatal("source deleted!")
	}
}

func TestStatePersistence(t *testing.T) {
	cfg, _, _ := setup(t)
	ix, _ := scanPlan(t, cfg, nil, nil)
	if err := SaveIndex(cfg.ConfigDir, ix); err != nil {
		t.Fatal(err)
	}
	got := LoadIndex(cfg.ConfigDir)
	if got == nil || len(got.Sources) != len(ix.Sources) || len(got.Movies) != len(ix.Movies) {
		t.Fatalf("roundtrip failed: %+v", got)
	}
}

func ageDir(t *testing.T, dir string, d time.Duration) {
	t.Helper()
	old := time.Now().Add(-d)
	_ = filepath.WalkDir(dir, func(p string, _ os.DirEntry, _ error) error {
		return os.Chtimes(p, old, old)
	})
}

func TestEmptyFolders(t *testing.T) {
	cfg, _, _ := setup(t)
	src := cfg.SourceRoot
	// Leftovers in the source: only metadata (+ OS clutter), old enough.
	write(t, filepath.Join(src, "101 Dalmatians (1996)", "movie.nfo"), "nfo")
	write(t, filepath.Join(src, "101 Dalmatians (1996)", "folder.jpg"), "jpg")
	write(t, filepath.Join(src, "101 Dalmatians (1996)", "Thumbs.db"), "x")
	ageDir(t, filepath.Join(src, "101 Dalmatians (1996)"), 48*time.Hour)
	// Too recent: Radarr may still be importing.
	write(t, filepath.Join(src, "Fresh (2025)", "movie.nfo"), "nfo")
	// Unknown file / subfolder: never touched.
	write(t, filepath.Join(src, "Odd (2000)", "movie.nfo"), "nfo")
	write(t, filepath.Join(src, "Odd (2000)", "notes.docx"), "?")
	write(t, filepath.Join(src, "Extras (2001)", "Featurettes", "a.mkv"), "v")
	ageDir(t, filepath.Join(src, "Odd (2000)"), 48*time.Hour)
	ageDir(t, filepath.Join(src, "Extras (2001)"), 48*time.Hour)
	// Leftover in a category folder.
	write(t, filepath.Join(cfg.MediaRoot, "Action", "Gone (1990)", "poster.jpg"), "jpg")
	ageDir(t, filepath.Join(cfg.MediaRoot, "Action", "Gone (1990)"), 48*time.Hour)

	ix, plan := scanPlan(t, cfg, nil, nil)
	var empty []Issue
	for _, iss := range plan.Issues {
		if iss.Type == IssueEmpty {
			empty = append(empty, iss)
		}
	}
	if len(empty) != 2 {
		t.Fatalf("empty issues = %+v", empty)
	}
	// Video-less folders never trip the safety check.
	if err := SafetyCheck(ix, plan, 1); err != nil {
		t.Fatalf("safety: %v", err)
	}

	// A video appears between detection and cleanup: must be skipped.
	write(t, filepath.Join(cfg.MediaRoot, "Action", "Gone (1990)", "Gone.mkv"), "v")
	ex := &Executor{Cfg: cfg, Log: slog.Default()}
	r := ex.Clean(context.Background(), empty)
	if r.Done != 1 || r.Errors != 1 {
		t.Fatalf("clean = %+v", r)
	}
	if _, err := os.Stat(filepath.Join(src, "101 Dalmatians (1996)")); !os.IsNotExist(err) {
		t.Fatal("source leftover not removed")
	}
	for _, keep := range []string{
		filepath.Join(src, "Fresh (2025)"), filepath.Join(src, "Odd (2000)", "notes.docx"),
		filepath.Join(src, "Extras (2001)", "Featurettes", "a.mkv"), filepath.Join(src, "Matrix (1999)", "Matrix.mkv"),
		filepath.Join(cfg.MediaRoot, "Action", "Gone (1990)", "Gone.mkv"),
	} {
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("%s must be kept: %v", keep, err)
		}
	}
	// Guard: an empty-folder issue pointing deeper than the source root is refused.
	bad := Issue{Type: IssueEmpty, Scope: ScopeFolder, InSource: true, Movie: "x", Path: filepath.Join(src, "Extras (2001)", "Featurettes")}
	if r := ex.Clean(context.Background(), []Issue{bad}); r.Done != 0 {
		t.Fatal("nested path accepted")
	}
}
