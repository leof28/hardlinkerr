package library

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/leof28/hardlinkerr/internal/config"
	"github.com/leof28/hardlinkerr/internal/fsx"
)

// Executor applies a plan to the filesystem.
type Executor struct {
	Cfg      config.Config
	Log      *slog.Logger
	DryRun   bool
	Progress ProgressFunc
}

// Result summarises an apply step.
type Result struct {
	Done    int      `json:"done"`
	Errors  int      `json:"errors"`
	Bytes   int64    `json:"bytes"`
	Samples []string `json:"samples,omitempty"` // first error messages
	Touched []string `json:"touched,omitempty"` // movie folders to rescan
	DryRun  bool     `json:"dryRun"`
}

func (r *Result) addErr(mu *sync.Mutex, msg string) {
	mu.Lock()
	r.Errors++
	if len(r.Samples) < 8 {
		r.Samples = append(r.Samples, msg)
	}
	mu.Unlock()
}

func (e *Executor) progress(phase string, done, total int) {
	if e.Progress != nil {
		e.Progress(phase, done, total)
	}
}

// Link creates the given hardlinks. Ops are grouped per destination folder so
// each folder is created once; folders are processed in parallel.
func (e *Executor) Link(ctx context.Context, ops []LinkOp) Result {
	res := Result{DryRun: e.DryRun}
	if len(ops) == 0 {
		return res
	}
	groups := map[string][]LinkOp{}
	touched := map[string]bool{}
	for _, op := range ops {
		dir := filepath.Dir(op.Dst)
		groups[dir] = append(groups[dir], op)
		touched[op.Movie] = true
	}
	dirs := sortedKeys(groups)
	uid, gid := e.Cfg.OwnerIDs()
	var (
		mu    sync.Mutex
		done  atomic.Int64
		total = len(ops)
	)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	e.progress("Création des hardlinks", 0, total)
	workers := e.Cfg.Workers
	if workers <= 0 {
		workers = 8
	}
	_ = parallel(ctx, workers, dirs, func(dir string) {
		if ctx.Err() != nil {
			return
		}
		if !fsx.Within(e.Cfg.MediaRoot, dir) || fsx.Within(e.Cfg.SourceRoot, dir) {
			res.addErr(&mu, "destination hors racine médias refusée : "+dir)
			return
		}
		if !e.DryRun {
			if err := fsx.MkdirAllOwned(dir, uid, gid); err != nil {
				res.addErr(&mu, fmt.Sprintf("mkdir %s : %v", dir, err))
				return
			}
		}
		for _, op := range groups[dir] {
			if ctx.Err() != nil {
				return
			}
			if e.DryRun {
				e.Log.Info("[simulation] lien", "src", op.Src, "dst", op.Dst)
				mu.Lock()
				res.Done++
				mu.Unlock()
			} else if err := fsx.LinkAtomic(op.Src, op.Dst); err != nil {
				res.addErr(&mu, fmt.Sprintf("%s → %s : %v", op.File, op.Folder, err))
				if errors.Is(err, fsx.ErrCrossDevice) {
					res.addErr(&mu, "Arrêt : le dossier source et la racine médias doivent être sur le même volume/dataset.")
					cancel()
					return
				}
			} else {
				mu.Lock()
				res.Done++
				mu.Unlock()
			}
			e.progress("Création des hardlinks", int(done.Add(1)), total)
		}
	})
	res.Touched = sortedKeys(touched)
	return res
}

// ErrSafety is returned when an automatic cleanup looks dangerous.
var ErrSafety = errors.New("nettoyage automatique bloqué par le garde-fou")

// SafetyCheck refuses automatic cleanups that would remove an abnormal share
// of the library (typically: source folder unmounted or Radarr glitch).
func SafetyCheck(ix *Index, plan *Plan, percent int) error {
	if !ix.RadarrOK {
		return fmt.Errorf("%w : Radarr n'a pas répondu lors du dernier scan", ErrSafety)
	}
	if len(ix.Sources) == 0 {
		return fmt.Errorf("%w : le dossier source est vide (non monté ?)", ErrSafety)
	}
	totalDirs := 0
	for _, m := range ix.Targets {
		totalDirs += len(m)
	}
	folderIssues := 0
	for _, iss := range plan.Issues {
		// Video-less folders free no media: they never count towards the threshold.
		if iss.Scope == ScopeFolder && iss.Type != IssueEmpty {
			folderIssues++
		}
	}
	if totalDirs > 0 && folderIssues > 5 && folderIssues*100 > totalDirs*percent {
		return fmt.Errorf("%w : %d dossiers sur %d seraient supprimés (> %d %%) — validez manuellement", ErrSafety, folderIssues, totalDirs, percent)
	}
	return nil
}

// Clean removes (or quarantines) the given issues.
func (e *Executor) Clean(ctx context.Context, issues []Issue) Result {
	res := Result{DryRun: e.DryRun}
	if len(issues) == 0 {
		return res
	}
	managed := e.Cfg.ManagedFolders()
	trash := e.trash()
	var mu sync.Mutex
	touched := map[string]bool{}
	e.progress("Nettoyage", 0, len(issues))
	// Folder issues first, then files; files inside removed folders are skipped.
	sort.SliceStable(issues, func(i, j int) bool { return issues[i].Scope == ScopeFolder && issues[j].Scope != ScopeFolder })
	removedDirs := map[string]bool{}
	for i, iss := range issues {
		if ctx.Err() != nil {
			break
		}
		e.progress("Nettoyage", i+1, len(issues))
		if iss.Type == IssueEmpty {
			if err := checkEmptyRemovable(e.Cfg, iss); err != nil {
				res.addErr(&mu, iss.Path+" : "+err.Error())
				continue
			}
		} else {
			root := filepath.Join(e.Cfg.MediaRoot, iss.Folder)
			if _, ok := managed[iss.Folder]; !ok || !fsx.Within(root, iss.Path) || fsx.Within(e.Cfg.SourceRoot, iss.Path) {
				res.addErr(&mu, "chemin refusé (hors dossiers gérés) : "+iss.Path)
				continue
			}
		}
		if removedDirs[filepath.Dir(iss.Path)] {
			continue
		}
		if e.DryRun {
			e.Log.Info("[simulation] suppression", "type", iss.Type, "path", iss.Path)
			res.Done++
			res.Bytes += iss.Size
			continue
		}
		var err error
		if iss.Scope == ScopeFolder {
			rel := filepath.Join(iss.Folder, iss.Movie)
			if iss.InSource {
				rel = filepath.Join(filepath.Base(e.Cfg.SourceRoot), iss.Movie)
			}
			err = trash.Remove(iss.Path, rel)
			if err == nil {
				removedDirs[iss.Path] = true
			}
		} else {
			err = trash.Remove(iss.Path, filepath.Join(iss.Folder, iss.Movie, iss.File))
			if err == nil {
				e.removeSidecarsIfEmpty(trash, filepath.Dir(iss.Path), filepath.Join(iss.Folder, iss.Movie))
			}
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			res.addErr(&mu, fmt.Sprintf("%s : %v", iss.Path, err))
			continue
		}
		res.Done++
		res.Bytes += iss.Size
		touched[iss.Movie] = true
		e.Log.Info("nettoyé", "type", iss.Type, "path", iss.Path, "quarantaine", trash.Enabled)
	}
	res.Touched = sortedKeys(touched)
	return res
}

// checkEmptyRemovable re-reads a video-less folder right before removing it:
// it must sit directly in the source folder or in a managed category folder,
// and still contain only sidecar files (no video, no subfolder, nothing unknown).
func checkEmptyRemovable(cfg config.Config, iss Issue) error {
	parent := filepath.Dir(filepath.Clean(iss.Path))
	if iss.InSource {
		if parent != filepath.Clean(cfg.SourceRoot) {
			return errors.New("chemin refusé (pas un sous-dossier direct de la source)")
		}
	} else {
		if _, ok := cfg.ManagedFolders()[iss.Folder]; !ok || parent != filepath.Join(filepath.Clean(cfg.MediaRoot), iss.Folder) {
			return errors.New("chemin refusé (hors dossiers gérés)")
		}
	}
	entries, err := os.ReadDir(iss.Path)
	if err != nil {
		return err
	}
	for _, en := range entries {
		name := en.Name()
		if en.Type().IsRegular() && isJunk(name) {
			continue
		}
		if !en.Type().IsRegular() || IsVideo(name) || !isLinkable(name) {
			return fmt.Errorf("ignoré : contient désormais « %s »", name)
		}
	}
	return nil
}

// removeSidecarsIfEmpty deletes a category movie folder once it holds no video.
func (e *Executor) removeSidecarsIfEmpty(t *Trash, dir, rel string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, en := range entries {
		if en.IsDir() || IsVideo(en.Name()) {
			return
		}
	}
	_ = t.Remove(dir, filepath.Join(rel, "_restes"))
}

func (e *Executor) trash() *Trash {
	return &Trash{Base: e.Cfg.TrashDir(), Enabled: e.Cfg.Cleanup.Quarantine}
}

// ---- Quarantine ----

// Trash moves removed items under Base/<timestamp>/... (same filesystem, so a
// rename: instant and reversible). Jellyfin skips it thanks to the dot prefix
// and a .ignore file.
type Trash struct {
	Base    string
	Enabled bool
	once    sync.Once
	batch   string
}

// Remove deletes path, or moves it into the quarantine under rel.
func (t *Trash) Remove(path, rel string) error {
	if _, err := os.Lstat(path); err != nil {
		return err
	}
	if !t.Enabled {
		return os.RemoveAll(path)
	}
	t.once.Do(func() { t.batch = time.Now().Format("20060102-150405") })
	dst := filepath.Join(t.Base, t.batch, rel)
	if err := os.MkdirAll(filepath.Dir(dst), 0o775); err != nil {
		return err
	}
	_ = os.WriteFile(filepath.Join(t.Base, ".ignore"), nil, 0o644)
	if _, err := os.Lstat(dst); err == nil {
		dst = fmt.Sprintf("%s.%d", dst, time.Now().UnixNano())
	}
	return os.Rename(path, dst)
}

// TrashBatch is one quarantine batch.
type TrashBatch struct {
	Name  string    `json:"name"`
	Time  time.Time `json:"time"`
	Items int       `json:"items"`
	Size  int64     `json:"size"`
}

// ListTrash returns quarantine batches, newest first.
func ListTrash(base string) []TrashBatch {
	entries, err := os.ReadDir(base)
	if err != nil {
		return nil
	}
	var out []TrashBatch
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		t, err := time.ParseInLocation("20060102-150405", e.Name(), time.Local)
		if err != nil {
			continue
		}
		b := TrashBatch{Name: e.Name(), Time: t}
		_ = filepath.WalkDir(filepath.Join(base, e.Name()), func(p string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				if IsVideo(d.Name()) {
					b.Items++
				}
				if info, err := d.Info(); err == nil {
					b.Size += info.Size()
				}
			}
			return nil
		})
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Time.After(out[j].Time) })
	return out
}

// PurgeTrash deletes batches older than days (all batches when days <= 0).
func PurgeTrash(base string, days int) (int, error) {
	n := 0
	for _, b := range ListTrash(base) {
		if days > 0 && time.Since(b.Time) < time.Duration(days)*24*time.Hour {
			continue
		}
		p := filepath.Join(base, b.Name)
		if !strings.HasPrefix(filepath.Base(filepath.Dir(p)), ".") {
			continue // paranoia: only ever purge inside the dot trash dir
		}
		if err := os.RemoveAll(p); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}
