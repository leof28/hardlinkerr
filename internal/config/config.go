// Package config loads, validates and persists hardlinkerr settings.
//
// config.json (written by the web UI) is the source of truth. A legacy
// config.yaml is read once when no config.json exists, then migrated.
// Environment variables always override the file.
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// MappingEntry maps a Radarr/TMDB label to a folder under MediaRoot.
type MappingEntry struct {
	Enabled bool   `json:"enabled"`
	Folder  string `json:"folder"`
}

// CronBlock holds cron automation settings.
type CronBlock struct {
	Enabled      bool   `json:"enabled"`
	CronSchedule string `json:"cronSchedule"`
}

// Cleanup modes.
const (
	CleanupManual = "manual"
	CleanupAuto   = "auto"
)

// CleanupConfig controls how orphan hardlinks are removed.
type CleanupConfig struct {
	// Mode is "manual" (list issues, user validates) or "auto" (applied after each sync).
	Mode string `json:"mode"`
	// Quarantine moves removed files to <mediaRoot>/.hardlinkerr-trash instead of deleting them.
	Quarantine bool `json:"quarantine"`
	// QuarantineDays before trash entries are purged for good.
	QuarantineDays int `json:"quarantineDays"`
	// SafetyPercent: auto cleanup refuses to run if it would remove more than this
	// share of the hardlinked movie folders (protects against an unmounted source).
	SafetyPercent int `json:"safetyPercent"`
}

// SeriesCheck toggles series orphan detection.
type SeriesCheck struct {
	Enabled bool `json:"enabled"`
}

// Config is the full application configuration.
type Config struct {
	RadarrURL        string                  `json:"radarrUrl"`
	RadarrAPIKey     string                  `json:"radarrApiKey"`
	SonarrURL        string                  `json:"sonarrUrl"`
	SonarrAPIKey     string                  `json:"sonarrApiKey"`
	SourceRoot       string                  `json:"sourceRoot"`
	MediaRoot        string                  `json:"mediaRoot"`
	SeriesSourceRoot string                  `json:"seriesSourceRoot"`
	SeriesCheckRoot  string                  `json:"seriesCheckRoot"`
	OwnerUser        string                  `json:"ownerUser"`
	OwnerGroup       string                  `json:"ownerGroup"`
	EnableGenres     bool                    `json:"enableGenres"`
	EnableStudios    bool                    `json:"enableStudios"`
	EnablePlatforms  bool                    `json:"enablePlatforms"`
	GenreMapping     map[string]MappingEntry `json:"genreMapping"`
	StudioMapping    map[string]MappingEntry `json:"studioMapping"`
	PlatformMapping  map[string]MappingEntry `json:"platformMapping"`
	TMDBAPIKey       string                  `json:"tmdbApiKey"`
	TMDBCountry      string                  `json:"tmdbCountry"`
	TMDBCacheDays    int                     `json:"tmdbCacheDays"`
	AutoSync         CronBlock               `json:"autoSync"`
	SeriesAutoCheck  CronBlock               `json:"seriesAutoCheck"`
	WebhookEnabled   bool                    `json:"webhookEnabled"`
	WebhookSecret    string                  `json:"webhookSecret"`
	SeriesCheck      SeriesCheck             `json:"seriesCheck"`
	JellystatURL     string                  `json:"jellystatUrl"`
	JellystatAPIKey  string                  `json:"jellystatApiKey"`
	TracearrURL      string                  `json:"tracearrUrl"`
	TracearrAPIKey   string                  `json:"tracearrApiKey"`
	SeerrURL         string                  `json:"seerrUrl"`
	SeerrAPIKey      string                  `json:"seerrApiKey"`
	Cleanup          CleanupConfig           `json:"cleanup"`
	// Workers is the number of parallel filesystem workers used while scanning.
	Workers int `json:"workers"`

	// Runtime only.
	ConfigDir  string `json:"-"`
	ListenAddr string `json:"-"`
	DryRun     bool   `json:"-"`
}

// Kinds of category mapping.
const (
	KindGenre    = "genre"
	KindStudio   = "studio"
	KindPlatform = "platform"
)

// Kinds lists every mapping kind in display order.
var Kinds = []string{KindGenre, KindStudio, KindPlatform}

// TrashDirName is the quarantine folder created under MediaRoot.
const TrashDirName = ".hardlinkerr-trash"

// Defaults returns a sensible default configuration.
func Defaults() Config {
	return Config{
		SourceRoot:       "/media/movies/A trier",
		MediaRoot:        "/media/movies",
		SeriesSourceRoot: "/media/series/Source",
		SeriesCheckRoot:  "/media/series/Check",
		EnableGenres:     true,
		EnableStudios:    true,
		EnablePlatforms:  true,
		GenreMapping:     map[string]MappingEntry{},
		StudioMapping:    map[string]MappingEntry{},
		PlatformMapping:  map[string]MappingEntry{},
		TMDBCountry:      "FR",
		TMDBCacheDays:    7,
		AutoSync:         CronBlock{CronSchedule: "0 */6 * * *"},
		SeriesAutoCheck:  CronBlock{CronSchedule: "0 */12 * * *"},
		Cleanup: CleanupConfig{
			Mode:           CleanupManual,
			Quarantine:     true,
			QuarantineDays: 14,
			SafetyPercent:  25,
		},
		Workers:    8,
		ListenAddr: ":5000",
		ConfigDir:  "/app/config",
	}
}

// Store holds the live configuration and persists it.
type Store struct {
	mu   sync.RWMutex
	cfg  Config
	path string // config.json path
}

// Load builds a Store. explicit may point at a config.json or legacy config.yaml.
func Load(explicit string) (*Store, error) {
	cfg := Defaults()
	if v := os.Getenv("CONFIG_DIR"); v != "" {
		cfg.ConfigDir = v
	}
	if explicit != "" {
		cfg.ConfigDir = filepath.Dir(explicit)
	}
	jsonPath := filepath.Join(cfg.ConfigDir, "config.json")

	var src string
	switch {
	case explicit != "" && !isYAML(explicit):
		src = explicit
		jsonPath = explicit
	case fileExists(jsonPath):
		src = jsonPath
	case explicit != "" && isYAML(explicit):
		src = explicit
	default:
		for _, n := range []string{"config.yaml", "config.yml"} {
			if p := filepath.Join(cfg.ConfigDir, n); fileExists(p) {
				src = p
				break
			}
		}
	}

	if src != "" {
		data, err := os.ReadFile(src)
		if err != nil {
			return nil, fmt.Errorf("lecture config: %w", err)
		}
		if isYAML(src) {
			data, err = yamlToJSON(data)
			if err != nil {
				return nil, fmt.Errorf("config yaml %s: %w", src, err)
			}
		}
		if err := json.Unmarshal(data, &cfg); err != nil {
			return nil, fmt.Errorf("config %s: %w", src, err)
		}
	}
	cfg.normalize()
	s := &Store{cfg: cfg, path: jsonPath}
	// One-time migration yaml -> json so UI edits are persisted.
	if src != "" && isYAML(src) && !fileExists(jsonPath) {
		_ = s.write(cfg)
	}
	applyEnv(&s.cfg)
	return s, nil
}

// Get returns a copy of the current config.
func (s *Store) Get() Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	c := s.cfg
	c.GenreMapping = cloneMap(c.GenreMapping)
	c.StudioMapping = cloneMap(c.StudioMapping)
	c.PlatformMapping = cloneMap(c.PlatformMapping)
	return c
}

// Path returns the config.json path.
func (s *Store) Path() string { return s.path }

// Update applies fn to a copy of the config, validates and persists it.
func (s *Store) Update(fn func(*Config)) (Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.cfg
	c.GenreMapping = cloneMap(c.GenreMapping)
	c.StudioMapping = cloneMap(c.StudioMapping)
	c.PlatformMapping = cloneMap(c.PlatformMapping)
	fn(&c)
	c.normalize()
	if err := c.Validate(); err != nil {
		return s.cfg, err
	}
	if err := s.write(c); err != nil {
		return s.cfg, err
	}
	s.cfg = c
	return c, nil
}

func (s *Store) write(c Config) error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(s.path, data, 0o600)
}

// Validate checks settings that would make the engine unsafe.
func (c Config) Validate() error {
	if c.SourceRoot != "" && c.MediaRoot != "" {
		if filepath.Clean(c.SourceRoot) == filepath.Clean(c.MediaRoot) {
			return fmt.Errorf("le dossier source et la racine médias doivent être différents")
		}
	}
	src := filepath.Base(filepath.Clean(c.SourceRoot))
	for _, kind := range Kinds {
		for name, e := range c.Mapping(kind) {
			if e.Folder == "" {
				continue
			}
			if strings.ContainsAny(e.Folder, `/\`) || e.Folder == "." || e.Folder == ".." {
				return fmt.Errorf("dossier invalide pour %q : %q (un seul niveau, sans / ni \\)", name, e.Folder)
			}
			if e.Folder == src || e.Folder == TrashDirName {
				return fmt.Errorf("le dossier %q de %q est réservé", e.Folder, name)
			}
		}
	}
	return nil
}

func (c *Config) normalize() {
	if c.GenreMapping == nil {
		c.GenreMapping = map[string]MappingEntry{}
	}
	if c.StudioMapping == nil {
		c.StudioMapping = map[string]MappingEntry{}
	}
	if c.PlatformMapping == nil {
		c.PlatformMapping = map[string]MappingEntry{}
	}
	for _, kind := range Kinds {
		m := c.Mapping(kind)
		for k, e := range m {
			e.Folder = strings.TrimSpace(e.Folder)
			m[k] = e
		}
	}
	c.RadarrURL = normURL(c.RadarrURL)
	c.SonarrURL = normURL(c.SonarrURL)
	c.JellystatURL = normURL(c.JellystatURL)
	c.TracearrURL = normURL(c.TracearrURL)
	c.SeerrURL = normURL(c.SeerrURL)
	c.TMDBCountry = strings.ToUpper(strings.TrimSpace(c.TMDBCountry))
	if c.TMDBCountry == "" {
		c.TMDBCountry = "FR"
	}
	if c.TMDBCacheDays <= 0 {
		c.TMDBCacheDays = 7
	}
	if c.Cleanup.Mode != CleanupAuto {
		c.Cleanup.Mode = CleanupManual
	}
	if c.Cleanup.QuarantineDays <= 0 {
		c.Cleanup.QuarantineDays = 14
	}
	if c.Cleanup.SafetyPercent <= 0 || c.Cleanup.SafetyPercent > 100 {
		c.Cleanup.SafetyPercent = 25
	}
	if c.Workers <= 0 {
		c.Workers = 8
	}
	if c.Workers > 64 {
		c.Workers = 64
	}
	if c.AutoSync.CronSchedule == "" {
		c.AutoSync.CronSchedule = "0 */6 * * *"
	}
	if c.SeriesAutoCheck.CronSchedule == "" {
		c.SeriesAutoCheck.CronSchedule = "0 */12 * * *"
	}
}

func normURL(u string) string {
	u = strings.TrimRight(strings.TrimSpace(u), "/")
	if u != "" && !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		u = "http://" + u
	}
	return u
}

// Mapping returns the mapping table for a kind.
func (c Config) Mapping(kind string) map[string]MappingEntry {
	switch kind {
	case KindGenre:
		return c.GenreMapping
	case KindStudio:
		return c.StudioMapping
	case KindPlatform:
		return c.PlatformMapping
	}
	return nil
}

// KindEnabled reports whether a whole mapping kind is switched on.
func (c Config) KindEnabled(kind string) bool {
	switch kind {
	case KindGenre:
		return c.EnableGenres
	case KindStudio:
		return c.EnableStudios
	case KindPlatform:
		return c.EnablePlatforms && c.TMDBAPIKey != ""
	}
	return false
}

// EnabledMappings returns label -> folder for active entries of a kind.
func (c Config) EnabledMappings(kind string) map[string]string {
	out := map[string]string{}
	if !c.KindEnabled(kind) {
		return out
	}
	for name, e := range c.Mapping(kind) {
		if e.Enabled && e.Folder != "" {
			out[name] = e.Folder
		}
	}
	return out
}

// ManagedFolders returns every folder hardlinkerr owns under MediaRoot
// (enabled or not), mapped to whether at least one active mapping uses it.
func (c Config) ManagedFolders() map[string]bool {
	out := map[string]bool{}
	for _, kind := range Kinds {
		active := c.KindEnabled(kind)
		for _, e := range c.Mapping(kind) {
			if e.Folder == "" {
				continue
			}
			out[e.Folder] = out[e.Folder] || (active && e.Enabled)
		}
	}
	return out
}

// OwnerIDs parses OwnerUser/OwnerGroup (-1 when unset).
func (c Config) OwnerIDs() (uid, gid int) {
	uid, gid = -1, -1
	if n, err := strconv.Atoi(strings.TrimSpace(c.OwnerUser)); err == nil {
		uid = n
	}
	if n, err := strconv.Atoi(strings.TrimSpace(c.OwnerGroup)); err == nil {
		gid = n
	}
	return
}

// RadarrConfigured reports whether Radarr credentials are present.
func (c Config) RadarrConfigured() bool { return c.RadarrURL != "" && c.RadarrAPIKey != "" }

// SonarrConfigured reports whether Sonarr credentials are present.
func (c Config) SonarrConfigured() bool { return c.SonarrURL != "" && c.SonarrAPIKey != "" }

// JellystatConfigured reports whether Jellystat credentials are present.
func (c Config) JellystatConfigured() bool { return c.JellystatURL != "" && c.JellystatAPIKey != "" }

// TracearrConfigured reports whether Tracearr credentials are present.
func (c Config) TracearrConfigured() bool { return c.TracearrURL != "" && c.TracearrAPIKey != "" }

// SeerrConfigured reports whether Jellyseerr/Overseerr credentials are present.
func (c Config) SeerrConfigured() bool { return c.SeerrURL != "" && c.SeerrAPIKey != "" }

// TrashDir returns the quarantine directory.
func (c Config) TrashDir() string { return filepath.Join(c.MediaRoot, TrashDirName) }

func applyEnv(cfg *Config) {
	str := func(key string, dst *string) {
		if v := os.Getenv(key); v != "" {
			*dst = v
		}
	}
	str("RADARR_URL", &cfg.RadarrURL)
	str("API_KEY", &cfg.RadarrAPIKey)
	str("RADARR_API_KEY", &cfg.RadarrAPIKey)
	str("SONARR_URL", &cfg.SonarrURL)
	str("SONARR_API_KEY", &cfg.SonarrAPIKey)
	str("SOURCE_ROOT", &cfg.SourceRoot)
	str("MEDIA_ROOT", &cfg.MediaRoot)
	str("SERIES_SOURCE_ROOT", &cfg.SeriesSourceRoot)
	str("SERIES_CHECK_ROOT", &cfg.SeriesCheckRoot)
	str("OWNER_USER", &cfg.OwnerUser)
	str("OWNER_GROUP", &cfg.OwnerGroup)
	str("TMDB_API_KEY", &cfg.TMDBAPIKey)
	str("JELLYSTAT_URL", &cfg.JellystatURL)
	str("JELLYSTAT_API_KEY", &cfg.JellystatAPIKey)
	str("TRACEARR_URL", &cfg.TracearrURL)
	str("TRACEARR_API_KEY", &cfg.TracearrAPIKey)
	str("SEERR_URL", &cfg.SeerrURL)
	str("JELLYSEERR_URL", &cfg.SeerrURL)
	str("SEERR_API_KEY", &cfg.SeerrAPIKey)
	str("JELLYSEERR_API_KEY", &cfg.SeerrAPIKey)
	str("LISTEN_ADDR", &cfg.ListenAddr)
	if v := os.Getenv("DRY_RUN"); v != "" {
		cfg.DryRun, _ = strconv.ParseBool(v)
	}
	if v := os.Getenv("WORKERS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.Workers = n
		}
	}
	cfg.normalize()
}

// Secret placeholder shown in the UI instead of real API keys.
const Secret = "••••••••"

// KeepSecret returns old when the submitted value is the placeholder.
func KeepSecret(submitted, old string) string {
	if submitted == Secret {
		return old
	}
	return strings.TrimSpace(submitted)
}

// Mask returns the placeholder for non-empty secrets.
func Mask(v string) string {
	if v == "" {
		return ""
	}
	return Secret
}

// WriteFileAtomic writes data to a temp file in the same directory then renames it.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-"+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return err
	}
	_ = os.Chmod(name, perm)
	if err := os.Rename(name, path); err != nil {
		os.Remove(name)
		return err
	}
	return nil
}

func isYAML(p string) bool {
	e := strings.ToLower(filepath.Ext(p))
	return e == ".yaml" || e == ".yml"
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

func cloneMap(m map[string]MappingEntry) map[string]MappingEntry {
	out := make(map[string]MappingEntry, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
