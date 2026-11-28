package library

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"os"
	"path/filepath"
	"sort"

	"github.com/leof28/hardlinkerr/internal/config"
	"github.com/leof28/hardlinkerr/internal/fsx"
	"github.com/leof28/hardlinkerr/internal/sonarr"
)

// SeriesIssue is an orphan series folder in the series "Check" folder.
type SeriesIssue struct {
	ID         string `json:"id"`
	Series     string `json:"series"`
	Title      string `json:"title"`
	Path       string `json:"path"`
	Reason     string `json:"reason"`
	FileCount  int    `json:"fileCount"`
	Size       int64  `json:"size"`
	SonarrPath string `json:"sonarrPath,omitempty"`
}

// SeriesReport is the result of a series check.
type SeriesReport struct {
	Issues   []SeriesIssue `json:"issues"`
	Checked  int           `json:"checked"`
	SonarrOK bool          `json:"sonarrOk"`
	Warning  string        `json:"warning,omitempty"`
}

// DetectSeries lists folders of SeriesCheckRoot whose series is gone from
// SeriesSourceRoot / Sonarr (or unmonitored with no files and not downloading).
func DetectSeries(ctx context.Context, cfg config.Config, client *sonarr.Client, ignored []string) SeriesReport {
	rep := SeriesReport{}
	if !cfg.SeriesCheck.Enabled || cfg.SeriesCheckRoot == "" {
		return rep
	}
	names, err := listDirs(cfg.SeriesCheckRoot)
	if err != nil {
		rep.Warning = "Dossier Check illisible : " + err.Error()
		return rep
	}
	skip := map[string]bool{}
	for _, s := range ignored {
		skip[s] = true
	}

	byFolder := map[string]sonarr.Series{}
	byNorm := map[string]sonarr.Series{}
	active := map[int]struct{}{}
	if client != nil && cfg.SonarrConfigured() {
		list, err := client.AllSeries(ctx)
		if err != nil {
			rep.Warning = "Sonarr : " + err.Error()
		} else {
			rep.SonarrOK = true
			for _, s := range list {
				if f := s.FolderName(); f != "" {
					byFolder[f] = s
					byNorm[NormalizeFolder(f)] = s
				}
				if s.Title != "" {
					byNorm[NormalizeFolder(s.Title)] = s
				}
			}
			active, _ = client.ActiveSeriesIDs(ctx)
		}
	}
	srcNames, _ := listDirs(cfg.SeriesSourceRoot)
	srcSet := map[string]bool{}
	for _, n := range srcNames {
		srcSet[n] = true
		srcSet[NormalizeFolder(n)] = true
	}
	if len(srcNames) == 0 && !rep.SonarrOK {
		rep.Warning = "Ni Sonarr ni le dossier source séries ne sont disponibles : vérification annulée"
		return rep
	}

	for _, name := range names {
		if skip[name] {
			continue
		}
		rep.Checked++
		path := filepath.Join(cfg.SeriesCheckRoot, name)
		s, found := byFolder[name]
		if !found {
			s, found = byNorm[NormalizeFolder(name)]
		}
		var reason string
		if found {
			_, downloading := active[s.ID]
			if s.Statistics.EpisodeFileCount > 0 || s.Monitored || downloading {
				continue
			}
			reason = "Non monitorée et sans fichiers dans Sonarr"
		} else {
			if srcSet[name] || srcSet[NormalizeFolder(name)] {
				continue
			}
			if rep.SonarrOK {
				reason = "Absente de Sonarr et du dossier source"
			} else {
				reason = "Absente du dossier « " + filepath.Base(cfg.SeriesSourceRoot) + " »"
			}
		}
		fc, sz := countVideos(path)
		if fc == 0 {
			reason += " (dossier vide)"
		}
		h := sha1.Sum([]byte("series|" + path))
		rep.Issues = append(rep.Issues, SeriesIssue{
			ID: hex.EncodeToString(h[:8]), Series: name, Title: s.Title, Path: path, Reason: reason,
			FileCount: fc, Size: sz, SonarrPath: s.Path,
		})
	}
	sort.Slice(rep.Issues, func(i, j int) bool { return rep.Issues[i].Series < rep.Issues[j].Series })
	return rep
}

// RemoveSeries deletes (or quarantines) orphan series folders.
func RemoveSeries(cfg config.Config, issues []SeriesIssue, dryRun bool) Result {
	res := Result{DryRun: dryRun}
	t := &Trash{Base: filepath.Join(cfg.SeriesCheckRoot, config.TrashDirName), Enabled: cfg.Cleanup.Quarantine}
	for _, iss := range issues {
		if !fsx.Within(cfg.SeriesCheckRoot, iss.Path) || filepath.Dir(iss.Path) != filepath.Clean(cfg.SeriesCheckRoot) {
			res.Errors++
			res.Samples = append(res.Samples, "chemin refusé : "+iss.Path)
			continue
		}
		if dryRun {
			res.Done++
			res.Bytes += iss.Size
			continue
		}
		if err := t.Remove(iss.Path, iss.Series); err != nil && !os.IsNotExist(err) {
			res.Errors++
			res.Samples = append(res.Samples, err.Error())
			continue
		}
		res.Done++
		res.Bytes += iss.Size
	}
	return res
}

func countVideos(path string) (n int, size int64) {
	_ = filepath.WalkDir(path, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !IsVideo(d.Name()) {
			return nil
		}
		n++
		if info, err := d.Info(); err == nil {
			size += info.Size()
		}
		return nil
	})
	return
}
