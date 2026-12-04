package library

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/leof28/hardlinkerr/internal/config"
	"github.com/leof28/hardlinkerr/internal/fsx"
)

// Compute derives links to create, issues and statistics from an index.
// It is pure (no I/O) so it is cheap to re-run after any settings change.
func Compute(ix *Index, cfg config.Config, ignoredMovies []string) *Plan {
	p := &Plan{
		ByKey:      map[string]*MovieView{},
		Categories: map[string]map[string]int{},
		Stats:      Stats{IssuesByType: map[string]int{}},
	}
	for _, k := range config.Kinds {
		p.Categories[k] = map[string]int{}
	}
	ignored := map[string]bool{}
	for _, m := range ignoredMovies {
		ignored[m] = true
	}

	maps := map[string]map[string]string{}
	for _, k := range config.Kinds {
		maps[k] = cfg.EnabledMappings(k)
	}
	managed := cfg.ManagedFolders()
	platformOnly := platformOnlyFolders(cfg)

	// Radarr lookup by exact and normalized folder name.
	movieNorm := make(map[string]*Movie, len(ix.Movies))
	for k, m := range ix.Movies {
		movieNorm[NormalizeFolder(k)] = m
	}
	findMovie := func(folder string) *Movie {
		if m, ok := ix.Movies[folder]; ok {
			return m
		}
		return movieNorm[NormalizeFolder(folder)]
	}
	srcNorm := make(map[string]string, len(ix.Sources))
	for k := range ix.Sources {
		srcNorm[NormalizeFolder(k)] = k
	}
	findSource := func(folder string) (string, *Dir) {
		if d, ok := ix.Sources[folder]; ok {
			return folder, d
		}
		if k, ok := srcNorm[NormalizeFolder(folder)]; ok {
			return k, ix.Sources[k]
		}
		return "", nil
	}

	// Category counts for the mapping editor (all Radarr movies with a file).
	for _, m := range ix.Movies {
		if !m.HasFile {
			continue
		}
		for _, g := range m.Genres {
			p.Categories[config.KindGenre][g]++
		}
		if s := strings.TrimSpace(m.Studio); s != "" {
			p.Categories[config.KindStudio][s]++
		}
		for _, pl := range m.Platforms {
			p.Categories[config.KindPlatform][pl]++
		}
	}

	folderStats := map[string]*FolderStat{}
	fstat := func(folder string) *FolderStat {
		fs, ok := folderStats[folder]
		if !ok {
			fs = &FolderStat{Folder: folder, Active: managed[folder]}
			folderStats[folder] = fs
		}
		return fs
	}

	// ---- Movies present in the source folder ----
	srcKeys := sortedKeys(ix.Sources)
	for _, sk := range srcKeys {
		src := ix.Sources[sk]
		m := findMovie(sk)
		if len(src.Videos()) == 0 {
			if !ignored[sk] && isStaleEmpty(src, ix) {
				title := sk
				if m != nil {
					title = m.Title
					if m.Year > 0 {
						title = fmt.Sprintf("%s (%d)", m.Title, m.Year)
					}
				}
				p.addIssue(Issue{Type: IssueEmpty, Scope: ScopeFolder, Movie: sk, Title: title, InSource: true,
					Place: filepath.Base(cfg.SourceRoot), Path: filepath.Join(cfg.SourceRoot, sk),
					Reason: "Aucune vidéo, seulement " + describeFiles(src), Size: dirSize(src)})
			}
			continue
		}
		if m == nil {
			p.Unknown = append(p.Unknown, sk)
			continue
		}
		if len(src.Videos()) == 0 {
			continue
		}
		if !m.HasFile {
			continue
		}
		want := filesToLink(src, m.Official)
		v := &MovieView{Movie: m, SourceDir: sk, State: StateNone, Mod: src.Mod}
		for _, f := range want {
			if f.IsVideo() {
				v.Size += f.Size
				if v.VideoName == "" {
					v.VideoName = f.Name
				}
			}
		}

		for _, t := range desiredTargets(m, maps) {
			ts := TargetState{Folder: t.folder, Kinds: t.kinds, Categories: t.cats, Want: len(want)}
			dir := ix.Targets[t.folder][sk]
			if dir == nil && sk != m.Key {
				dir = ix.Targets[t.folder][m.Key]
			}
			have := map[string]fsx.FileID{}
			if dir != nil {
				for _, f := range dir.Files {
					have[f.Name] = f.ID
				}
			}
			for _, f := range want {
				if id, ok := have[f.Name]; ok && id == f.ID {
					ts.Have++
					if f.IsVideo() {
						v.SavedBytes += f.Size
					}
					continue
				}
				_, exists := have[f.Name]
				p.Links = append(p.Links, LinkOp{
					Movie: sk, Folder: t.folder, File: f.Name,
					Src:     filepath.Join(cfg.SourceRoot, sk, f.Name),
					Dst:     filepath.Join(cfg.MediaRoot, t.folder, sk, f.Name),
					Replace: exists,
				})
			}
			switch {
			case ts.Have >= ts.Want:
				ts.State = StateOK
			case ts.Have == 0:
				ts.State = StateMissing
			default:
				ts.State = StatePartial
			}
			fs := fstat(t.folder)
			fs.Kinds = mergeKinds(fs.Kinds, t.kinds)
			fs.Movies++
			if ts.State == StateOK {
				fs.Linked++
				fs.Size += v.Size
			}
			v.Targets = append(v.Targets, ts)
		}
		v.State = aggregateState(v.Targets)
		p.Views = append(p.Views, v)
		p.ByKey[sk] = v
		if m.Key != sk {
			p.ByKey[m.Key] = v
		}
	}

	// ---- Cleanup issues: walk every managed category folder ----
	roots := sortedKeys(ix.Targets)
	for _, root := range roots {
		if _, ok := managed[root]; !ok {
			continue
		}
		active := managed[root]
		for _, folder := range sortedKeys(ix.Targets[root]) {
			if ignored[folder] {
				continue
			}
			dir := ix.Targets[root][folder]
			videos := dir.Videos()
			dirPath := filepath.Join(cfg.MediaRoot, root, folder)
			if len(videos) == 0 {
				if isStaleEmpty(dir, ix) {
					p.addIssue(Issue{Type: IssueEmpty, Scope: ScopeFolder, Movie: folder, Title: folder, Folder: root,
						Place: root, Path: dirPath, Reason: "Aucune vidéo, seulement " + describeFiles(dir), Size: dirSize(dir)})
				}
				continue
			}
			m := findMovie(folder)
			title := folder
			if m != nil {
				title = m.Title
				if m.Year > 0 {
					title = fmt.Sprintf("%s (%d)", m.Title, m.Year)
				}
			}
			sk, src := findSource(folder)
			folderIssue := func(typ, reason string, correct []string) {
				iss := Issue{Type: typ, Scope: ScopeFolder, Movie: folder, Title: title, Folder: root, Place: root,
					Path: dirPath, Reason: reason, Size: dirVideoSize(dir), Correct: correct}
				for _, f := range videos {
					if f.Nlink == 1 {
						iss.LastRef = true
					}
				}
				p.addIssue(iss)
			}
			switch {
			case src == nil:
				folderIssue(IssueSourceMissing, `Dossier absent de « `+filepath.Base(cfg.SourceRoot)+` »`, nil)
				continue
			case m == nil:
				if ix.RadarrOK {
					folderIssue(IssueNotInRadarr, "Radarr ne connaît pas ce film", nil)
				}
				continue
			case !m.HasFile:
				folderIssue(IssueNoFile, "Radarr n'a pas de fichier pour ce film", nil)
				continue
			}

			// Folder still legitimate for this movie?
			desired := map[string]bool{}
			for _, t := range desiredTargets(m, maps) {
				desired[t.folder] = true
			}
			if !desired[root] {
				skip := platformOnly[root] && !m.PlatformsKnown
				if !skip {
					var correct []string
					for f := range desired {
						correct = append(correct, f)
					}
					sort.Strings(correct)
					reason := "Ne correspond plus à ce dossier"
					if !active {
						reason = "Mapping désactivé pour ce dossier"
					}
					folderIssue(IssueStale, reason, correct)
					continue
				}
			}

			// File level: every video must be the official source file.
			wantIDs := map[fsx.FileID]bool{}
			for _, f := range filesToLink(src, m.Official) {
				wantIDs[f.ID] = true
			}
			srcIDs := map[fsx.FileID]string{}
			for _, f := range src.Files {
				srcIDs[f.ID] = f.Name
			}
			for _, f := range videos {
				if wantIDs[f.ID] {
					continue
				}
				iss := Issue{Scope: ScopeFile, Movie: folder, Title: title, Folder: root, Place: root, File: f.Name,
					Path: filepath.Join(dirPath, f.Name), Size: f.Size, LastRef: f.Nlink == 1}
				if name, ok := srcIDs[f.ID]; ok {
					iss.Type = IssueDuplicate
					iss.Reason = "Lié à « " + name + " », qui n'est pas le fichier officiel Radarr"
				} else {
					iss.Type = IssueReplaced
					if f.Nlink == 1 {
						iss.Reason = "Plus aucun lien avec la source (ancienne version ou copie)"
					} else {
						iss.Reason = "Ne correspond plus au fichier source (remplacé par Radarr)"
					}
				}
				p.addIssue(iss)
			}
			_ = sk
		}
	}

	// ---- Stats ----
	st := &p.Stats
	for _, v := range p.Views {
		st.Movies++
		st.TotalSize += v.Size
		st.SavedBytes += v.SavedBytes
		switch v.State {
		case StateOK:
			st.Complete++
		case StatePartial:
			st.Partial++
		case StateMissing:
			st.Missing++
		default:
			st.Uncategorized++
		}
		for _, t := range v.Targets {
			st.Links += t.Have
		}
	}
	for _, iss := range p.Issues {
		if v := p.ByKey[iss.Movie]; v != nil {
			v.Issues++
		}
	}
	st.Unknown = len(p.Unknown)
	st.PendingLinks = len(p.Links)
	st.Issues = len(p.Issues)
	for f := range managed {
		fstat(f)
	}
	for _, fs := range folderStats {
		st.Folders = append(st.Folders, *fs)
	}
	sort.Slice(st.Folders, func(i, j int) bool {
		if st.Folders[i].Movies != st.Folders[j].Movies {
			return st.Folders[i].Movies > st.Folders[j].Movies
		}
		return st.Folders[i].Folder < st.Folders[j].Folder
	})
	sort.SliceStable(p.Views, func(i, j int) bool { return p.Views[i].Mod > p.Views[j].Mod })
	return p
}

func (p *Plan) addIssue(iss Issue) {
	h := sha1.Sum([]byte(iss.Type + "|" + iss.Path))
	iss.ID = hex.EncodeToString(h[:8])
	p.Issues = append(p.Issues, iss)
	p.Stats.IssuesByType[iss.Type]++
}

type target struct {
	folder string
	kinds  []string
	cats   []string
}

// desiredTargets returns the category folders a movie belongs to.
func desiredTargets(m *Movie, maps map[string]map[string]string) []target {
	idx := map[string]int{}
	var out []target
	add := func(kind, cat string) {
		folder, ok := maps[kind][cat]
		if !ok {
			return
		}
		if i, ok := idx[folder]; ok {
			out[i].cats = append(out[i].cats, cat)
			out[i].kinds = mergeKinds(out[i].kinds, []string{kind})
			return
		}
		idx[folder] = len(out)
		out = append(out, target{folder: folder, kinds: []string{kind}, cats: []string{cat}})
	}
	for _, g := range m.Genres {
		add(config.KindGenre, g)
	}
	if s := strings.TrimSpace(m.Studio); s != "" {
		add(config.KindStudio, s)
	}
	for _, pl := range m.Platforms {
		add(config.KindPlatform, pl)
	}
	return out
}

// filesToLink returns the source files to hardlink: the official Radarr video
// (all videos if it can't be identified) plus subtitles/artwork/nfo.
func filesToLink(src *Dir, official string) []File {
	hasOfficial := false
	if official != "" {
		for _, f := range src.Files {
			if f.Name == official {
				hasOfficial = true
				break
			}
		}
	}
	out := make([]File, 0, len(src.Files))
	for _, f := range src.Files {
		if f.IsVideo() && hasOfficial && f.Name != official {
			continue
		}
		out = append(out, f)
	}
	return out
}

func platformOnlyFolders(cfg config.Config) map[string]bool {
	byFolder := map[string]map[string]bool{}
	for _, k := range config.Kinds {
		for _, e := range cfg.Mapping(k) {
			if e.Folder == "" {
				continue
			}
			if byFolder[e.Folder] == nil {
				byFolder[e.Folder] = map[string]bool{}
			}
			byFolder[e.Folder][k] = true
		}
	}
	out := map[string]bool{}
	for f, ks := range byFolder {
		if len(ks) == 1 && ks[config.KindPlatform] {
			out[f] = true
		}
	}
	return out
}

func aggregateState(ts []TargetState) string {
	if len(ts) == 0 {
		return StateNone
	}
	ok, none := 0, 0
	for _, t := range ts {
		switch t.State {
		case StateOK:
			ok++
		case StateMissing:
			none++
		}
	}
	switch {
	case ok == len(ts):
		return StateOK
	case none == len(ts):
		return StateMissing
	}
	return StatePartial
}

func mergeKinds(a, b []string) []string {
	for _, k := range b {
		found := false
		for _, x := range a {
			if x == k {
				found = true
				break
			}
		}
		if !found {
			a = append(a, k)
		}
	}
	return a
}

// isStaleEmpty reports a folder holding only sidecar files, untouched for EmptyMinAge.
func isStaleEmpty(d *Dir, ix *Index) bool {
	if d.Other > 0 || len(d.Videos()) > 0 {
		return false
	}
	now := ix.Scanned
	if now.IsZero() {
		now = time.Now()
	}
	return now.Sub(time.Unix(d.Mod, 0)) >= EmptyMinAge
}

func dirSize(d *Dir) int64 {
	var n int64
	for _, f := range d.Files {
		n += f.Size
	}
	return n
}

// describeFiles summarises a video-less folder: "movie.nfo, folder.jpg" or "3 fichiers".
func describeFiles(d *Dir) string {
	switch n := len(d.Files); {
	case n == 0:
		return "un dossier vide"
	case n <= 3:
		names := make([]string, n)
		for i, f := range d.Files {
			names[i] = f.Name
		}
		return strings.Join(names, ", ")
	default:
		return fmt.Sprintf("%d fichiers de métadonnées", n)
	}
}

func dirVideoSize(d *Dir) int64 {
	var n int64
	for _, f := range d.Files {
		if f.IsVideo() {
			n += f.Size
		}
	}
	return n
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
