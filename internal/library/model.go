// Package library is hardlinkerr's engine: it indexes the source folder and
// the category folders by inode, computes what must be linked or cleaned, and
// applies it.
package library

import (
	"path/filepath"
	"strings"
	"time"

	"github.com/leof28/hardlinkerr/internal/fsx"
)

var videoExts = map[string]bool{
	".mkv": true, ".mp4": true, ".avi": true, ".m4v": true, ".ts": true, ".mov": true, ".m2ts": true, ".wmv": true,
}

var sidecarExts = map[string]bool{
	".srt": true, ".sub": true, ".idx": true, ".ass": true, ".ssa": true, ".vtt": true, ".sup": true,
	".nfo": true, ".jpg": true, ".jpeg": true, ".png": true, ".webp": true, ".txt": true,
}

// IsVideo reports whether name is a video file.
func IsVideo(name string) bool { return videoExts[strings.ToLower(filepath.Ext(name))] }

// isJunk reports OS clutter files that never make a folder "non-empty".
func isJunk(name string) bool {
	switch strings.ToLower(name) {
	case ".ds_store", "thumbs.db", "desktop.ini", ".directory":
		return true
	}
	return strings.HasPrefix(name, "._")
}

func isLinkable(name string) bool {
	e := strings.ToLower(filepath.Ext(name))
	return videoExts[e] || sidecarExts[e]
}

// File is one indexed file.
type File struct {
	Name  string     `json:"n"`
	Size  int64      `json:"s"`
	ID    fsx.FileID `json:"id"`
	Nlink uint64     `json:"l,omitempty"`
}

// IsVideo reports whether the file is a video.
func (f File) IsVideo() bool { return IsVideo(f.Name) }

// Dir is one movie folder, in the source or in a category folder.
type Dir struct {
	Name  string `json:"name"`
	Files []File `json:"files"`
	Mod   int64  `json:"mod"`
	// Other counts entries that are neither videos nor known sidecar files
	// (subfolders, unknown files). A folder with Other > 0 is never treated as empty.
	Other int `json:"other,omitempty"`
}

// Videos returns the video files.
func (d *Dir) Videos() []File {
	var out []File
	for _, f := range d.Files {
		if f.IsVideo() {
			out = append(out, f)
		}
	}
	return out
}

// Movie is the Radarr view of a movie, enriched with TMDB/Jellystat data.
type Movie struct {
	Key            string     `json:"key"` // Radarr folder name
	RadarrID       int        `json:"radarrId"`
	Title          string     `json:"title"`
	OriginalTitle  string     `json:"originalTitle,omitempty"`
	Year           int        `json:"year,omitempty"`
	TMDBID         int        `json:"tmdbId,omitempty"`
	Genres         []string   `json:"genres,omitempty"`
	Studio         string     `json:"studio,omitempty"`
	Platforms      []string   `json:"platforms,omitempty"`
	PlatformsKnown bool       `json:"platformsKnown,omitempty"`
	Poster         string     `json:"poster,omitempty"`
	Added          string     `json:"added,omitempty"`
	HasFile        bool       `json:"hasFile"`
	Official       string     `json:"official,omitempty"`
	WatchDates     []string   `json:"watchDates,omitempty"`
	Watch          *WatchInfo `json:"watch,omitempty"`
}

// WatchInfo summarises who watched a movie (from Tracearr) and who asked for it (from Seerr).
type WatchInfo struct {
	Plays     int         `json:"plays"`
	Completed int         `json:"completed"`          // plays watched to the end
	LastSeen  int64       `json:"lastSeen,omitempty"` // last completed play (unix)
	WatchMs   int64       `json:"watchMs"`
	Last      int64       `json:"last,omitempty"` // unix seconds
	Viewers   []Viewer    `json:"viewers,omitempty"`
	Recent    []PlayBrief `json:"recent,omitempty"`
	Requester *Requester  `json:"requester,omitempty"`
}

// Viewer is one person's history with a movie.
type Viewer struct {
	UserID  string  `json:"userId"`
	Name    string  `json:"name"`
	Plays   int     `json:"plays"`
	WatchMs int64   `json:"watchMs"`
	Percent float64 `json:"percent"` // furthest progress reached, 0-100
	Watched bool    `json:"watched"`
	Last    int64   `json:"last"`
	Device  string  `json:"device,omitempty"`
}

// Abandoned reports a viewing started but left before the end.
func (v Viewer) Abandoned() bool { return !v.Watched && v.Percent >= AbandonMinPercent }

// AbandonMinPercent: below this, a play is treated as a quick look, not an abandon.
const AbandonMinPercent = 5

// PlayBrief is one viewing session for display.
type PlayBrief struct {
	Name    string  `json:"name"`
	Start   int64   `json:"start"`
	WatchMs int64   `json:"watchMs"`
	Percent float64 `json:"percent"`
	Watched bool    `json:"watched"`
	Device  string  `json:"device,omitempty"`
}

// Requester is the person who requested the movie in Seerr.
type Requester struct {
	Name    string `json:"name"`
	At      int64  `json:"at,omitempty"`
	UserID  string `json:"userId,omitempty"` // matched Tracearr identity, "" when unknown
	Matched bool   `json:"matched"`
}

// Watch states, for filters and display.
const (
	WatchNone      = "never"
	WatchSeen      = "seen"
	WatchAbandoned = "abandoned"
	WatchUnknown   = ""
)

// State returns the overall watch state of a movie.
func (w *WatchInfo) State() string {
	if w == nil {
		return WatchUnknown
	}
	abandoned := false
	for _, v := range w.Viewers {
		if v.Watched {
			return WatchSeen
		}
		if v.Abandoned() {
			abandoned = true
		}
	}
	if abandoned {
		return WatchAbandoned
	}
	return WatchNone
}

// MaxPercent returns the furthest progress any viewer reached.
func (w *WatchInfo) MaxPercent() float64 {
	m := 0.0
	if w != nil {
		for _, v := range w.Viewers {
			if v.Percent > m {
				m = v.Percent
			}
		}
	}
	return m
}

// RequesterView returns the requester's own viewing, if any.
func (w *WatchInfo) RequesterView() *Viewer {
	if w == nil || w.Requester == nil || w.Requester.UserID == "" {
		return nil
	}
	for i := range w.Viewers {
		if w.Viewers[i].UserID == w.Requester.UserID {
			return &w.Viewers[i]
		}
	}
	return nil
}

// RequesterState: "seen", "abandoned", "never", or "" when there is no (matched) requester.
func (w *WatchInfo) RequesterState() string {
	if w == nil || w.Requester == nil || !w.Requester.Matched {
		return WatchUnknown
	}
	v := w.RequesterView()
	switch {
	case v == nil:
		return WatchNone
	case v.Watched:
		return WatchSeen
	case v.Abandoned():
		return WatchAbandoned
	}
	return WatchNone
}

// Index is the raw result of a scan. It is persisted between runs.
type Index struct {
	Scanned    time.Time                  `json:"scanned"`
	Duration   time.Duration              `json:"duration"`
	RadarrOK   bool                       `json:"radarrOk"`
	JellyOK    bool                       `json:"jellyOk"`
	WatchOK    bool                       `json:"watchOk"`    // Tracearr data available
	RequestsOK bool                       `json:"requestsOk"` // Seerr data available
	Movies     map[string]*Movie          `json:"movies"`     // key: Radarr folder name
	Sources    map[string]*Dir            `json:"sources"`    // key: folder name in SourceRoot
	Targets    map[string]map[string]*Dir `json:"targets"`    // category folder -> movie folder -> dir
	Warnings   []string                   `json:"warnings,omitempty"`
	FilesSeen  int                        `json:"filesSeen"`
	SourceRoot string                     `json:"sourceRoot"`
	MediaRoot  string                     `json:"mediaRoot"`
}

// NewIndex returns an empty index.
func NewIndex() *Index {
	return &Index{Movies: map[string]*Movie{}, Sources: map[string]*Dir{}, Targets: map[string]map[string]*Dir{}}
}

// Clone returns a shallow copy whose maps can be modified independently.
func (ix *Index) Clone() *Index {
	out := *ix
	out.Movies = make(map[string]*Movie, len(ix.Movies))
	for k, v := range ix.Movies {
		out.Movies[k] = v
	}
	out.Sources = make(map[string]*Dir, len(ix.Sources))
	for k, v := range ix.Sources {
		out.Sources[k] = v
	}
	out.Targets = make(map[string]map[string]*Dir, len(ix.Targets))
	for root, m := range ix.Targets {
		cp := make(map[string]*Dir, len(m))
		for k, v := range m {
			cp[k] = v
		}
		out.Targets[root] = cp
	}
	out.Warnings = append([]string(nil), ix.Warnings...)
	return &out
}

// Link states of a movie or of one category folder.
const (
	StateOK      = "ok"      // every expected file is hardlinked
	StatePartial = "partial" // some files missing
	StateMissing = "missing" // nothing linked yet
	StateNone    = "none"    // the movie matches no enabled category
)

// TargetState is the link status of a movie in one category folder.
type TargetState struct {
	Folder     string   `json:"folder"`
	Kinds      []string `json:"kinds"`
	Categories []string `json:"categories"`
	Have       int      `json:"have"`
	Want       int      `json:"want"`
	State      string   `json:"state"`
}

// MovieView is a movie as shown in the UI.
type MovieView struct {
	*Movie
	SourceDir  string        `json:"sourceDir"`
	VideoName  string        `json:"videoName"`
	Size       int64         `json:"size"`
	Targets    []TargetState `json:"targets"`
	State      string        `json:"state"`
	SavedBytes int64         `json:"savedBytes"`
	Issues     int           `json:"issues"`
	Mod        int64         `json:"mod"`
}

// LinkOp is one hardlink to create.
type LinkOp struct {
	Movie   string `json:"movie"`
	Folder  string `json:"folder"`
	File    string `json:"file"`
	Src     string `json:"src"`
	Dst     string `json:"dst"`
	Replace bool   `json:"replace"`
}

// Issue types.
const (
	IssueSourceMissing = "source_missing"
	IssueNotInRadarr   = "not_in_radarr"
	IssueNoFile        = "no_file"
	IssueReplaced      = "replaced"
	IssueDuplicate     = "duplicate"
	IssueStale         = "stale"
	IssueSeries        = "series_orphan"
	IssueEmpty         = "empty_folder"
)

// EmptyMinAge is how long a video-less folder must stay untouched before it is
// reported (avoids catching a folder Radarr is still importing into).
const EmptyMinAge = 2 * time.Hour

// IssueTypes lists movie issue types in display order.
var IssueTypes = []string{IssueSourceMissing, IssueReplaced, IssueDuplicate, IssueStale, IssueEmpty, IssueNotInRadarr, IssueNoFile}

// IssueLabel returns a short French label.
func IssueLabel(t string) string {
	switch t {
	case IssueSourceMissing:
		return "Source supprimée"
	case IssueReplaced:
		return "Ancienne version"
	case IssueDuplicate:
		return "Doublon"
	case IssueStale:
		return "Mauvais dossier"
	case IssueNotInRadarr:
		return "Inconnu de Radarr"
	case IssueNoFile:
		return "Sans fichier Radarr"
	case IssueSeries:
		return "Série orpheline"
	case IssueEmpty:
		return "Dossier sans vidéo"
	}
	return t
}

// IssueHelp explains an issue type.
func IssueHelp(t string) string {
	switch t {
	case IssueSourceMissing:
		return "Le film n'est plus dans le dossier source : ses hardlinks dans les dossiers de catégorie sont orphelins."
	case IssueReplaced:
		return "Fichier vidéo qui n'est plus lié à la source : ancienne version remplacée par Radarr (upgrade) ou simple copie."
	case IssueDuplicate:
		return "Vidéo liée à un fichier source qui n'est pas le fichier officiel Radarr."
	case IssueStale:
		return "Le film est dans un dossier qui ne correspond plus à ses genres / studio / plateformes (ou mapping désactivé)."
	case IssueNotInRadarr:
		return "Le dossier source existe mais Radarr ne connaît pas ce film."
	case IssueNoFile:
		return "Radarr n'a plus de fichier pour ce film (hasFile = false)."
	case IssueEmpty:
		return "Dossier qui ne contient plus que des métadonnées (nfo, images, sous-titres) : restes d'un film supprimé ou déplacé. Les dossiers contenant un sous-dossier ou un fichier inconnu sont toujours ignorés."
	}
	return ""
}

// Issue scopes.
const (
	ScopeFolder = "folder"
	ScopeFile   = "file"
)

// Issue is one cleanup candidate.
type Issue struct {
	ID       string   `json:"id"`
	Type     string   `json:"type"`
	Scope    string   `json:"scope"`
	Movie    string   `json:"movie"` // movie folder name
	Title    string   `json:"title"`
	Folder   string   `json:"folder"` // category folder ("" for the source folder or series)
	Place    string   `json:"place"`  // where it is, for display
	InSource bool     `json:"inSource,omitempty"`
	File     string   `json:"file,omitempty"`
	Path     string   `json:"path"`
	Reason   string   `json:"reason"`
	Size     int64    `json:"size"`
	Correct  []string `json:"correct,omitempty"`
	LastRef  bool     `json:"lastRef,omitempty"` // removing it deletes the data for good (nlink == 1)
}

// Stats summarises the library.
type Stats struct {
	Movies        int            `json:"movies"`
	Complete      int            `json:"complete"`
	Partial       int            `json:"partial"`
	Missing       int            `json:"missing"`
	Uncategorized int            `json:"uncategorized"`
	Unknown       int            `json:"unknown"`
	TotalSize     int64          `json:"totalSize"`
	SavedBytes    int64          `json:"savedBytes"`
	Links         int            `json:"links"`
	PendingLinks  int            `json:"pendingLinks"`
	Issues        int            `json:"issues"`
	IssuesByType  map[string]int `json:"issuesByType"`
	Folders       []FolderStat   `json:"folders"`
}

// FolderStat is the per category folder breakdown.
type FolderStat struct {
	Folder string   `json:"folder"`
	Kinds  []string `json:"kinds"`
	Movies int      `json:"movies"`
	Linked int      `json:"linked"`
	Size   int64    `json:"size"`
	Active bool     `json:"active"`
}

// Plan is everything derived from an Index + config.
type Plan struct {
	Views   []*MovieView          `json:"views"`
	ByKey   map[string]*MovieView `json:"-"`
	Links   []LinkOp              `json:"links"`
	Issues  []Issue               `json:"issues"`
	Unknown []string              `json:"unknown"` // source folders unknown to Radarr
	Stats   Stats                 `json:"stats"`
	// Categories found in Radarr/TMDB data, per kind, with movie counts.
	Categories map[string]map[string]int `json:"categories"`
}

// NormalizeFolder soft-matches folder names (dots/underscores/case).
func NormalizeFolder(name string) string {
	n := strings.NewReplacer(".", " ", "_", " ").Replace(name)
	return strings.Join(strings.Fields(strings.ToLower(n)), " ")
}
