// Package tmdb fetches streaming platforms from The Movie Database, with a
// persistent, expiring, concurrency-safe cache.
package tmdb

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/leof28/hardlinkerr/internal/httpx"
)

type entry struct {
	Platforms []string `json:"p"`
	Fetched   int64    `json:"t"`
}

// Client is safe for concurrent use. Share one instance for the process.
type Client struct {
	http      *httpx.Client
	cachePath string

	mu      sync.Mutex
	apiKey  string
	country string
	ttl     time.Duration
	cache   map[string]entry // key: country:tmdbID
	dirty   bool
}

// New creates a client whose cache lives in configDir/tmdb_cache.json.
func New(configDir string) *Client {
	c := &Client{
		// TMDB allows ~40-50 req/s; stay well under.
		http:      httpx.New(10 * time.Second).WithRateLimit(30 * time.Millisecond),
		cachePath: filepath.Join(configDir, "tmdb_cache.json"),
		cache:     map[string]entry{},
		ttl:       7 * 24 * time.Hour,
		country:   "FR",
	}
	c.load(configDir)
	return c
}

// Configure updates credentials and cache TTL (called when settings change).
func (c *Client) Configure(apiKey, country string, ttlDays int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.apiKey = strings.TrimSpace(apiKey)
	if country != "" {
		c.country = strings.ToUpper(country)
	}
	if ttlDays > 0 {
		c.ttl = time.Duration(ttlDays) * 24 * time.Hour
	}
}

// Enabled reports whether an API key is set.
func (c *Client) Enabled() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.apiKey != ""
}

func (c *Client) load(configDir string) {
	if data, err := os.ReadFile(c.cachePath); err == nil {
		_ = json.Unmarshal(data, &c.cache)
		return
	}
	// Migrate the legacy cache (map[tmdbID][]platform), marked as stale-ish:
	// it is reused but refreshed progressively.
	legacy := map[string][]string{}
	if data, err := os.ReadFile(filepath.Join(configDir, "platforms_cache.json")); err == nil {
		if json.Unmarshal(data, &legacy) == nil {
			old := time.Now().Add(-6 * 24 * time.Hour).Unix()
			for id, p := range legacy {
				c.cache["FR:"+id] = entry{Platforms: p, Fetched: old}
			}
			c.dirty = true
		}
	}
}

// Cached returns cached platforms and whether they are fresh.
func (c *Client) Cached(tmdbID int) (platforms []string, ok, fresh bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.cache[c.key(tmdbID)]
	if !ok {
		return nil, false, false
	}
	return append([]string(nil), e.Platforms...), true, time.Since(time.Unix(e.Fetched, 0)) < c.ttl
}

func (c *Client) key(id int) string { return fmt.Sprintf("%s:%d", c.country, id) }

// WatchProviders returns flatrate (subscription) platforms for a movie, using the cache when fresh.
func (c *Client) WatchProviders(ctx context.Context, tmdbID int) ([]string, error) {
	if tmdbID == 0 {
		return nil, nil
	}
	if p, ok, fresh := c.Cached(tmdbID); ok && fresh {
		return p, nil
	}
	c.mu.Lock()
	key, country, apiKey := c.key(tmdbID), c.country, c.apiKey
	c.mu.Unlock()
	if apiKey == "" {
		return nil, fmt.Errorf("clé TMDB absente")
	}
	url := fmt.Sprintf("https://api.themoviedb.org/3/movie/%d/watch/providers?api_key=%s", tmdbID, apiKey)
	body, status, err := c.http.Get(ctx, url, nil)
	if err != nil {
		if status == 404 { // unknown movie: cache the emptiness
			c.store(key, nil)
			return nil, nil
		}
		// Keep serving the stale value if we have one.
		if p, ok, _ := c.Cached(tmdbID); ok {
			return p, nil
		}
		return nil, err
	}
	var resp struct {
		Results map[string]struct {
			Flatrate []struct {
				ProviderName string `json:"provider_name"`
			} `json:"flatrate"`
		} `json:"results"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, err
	}
	var out []string
	seen := map[string]bool{}
	for _, p := range resp.Results[country].Flatrate {
		n := strings.TrimSpace(p.ProviderName)
		if n != "" && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	c.store(key, out)
	return out, nil
}

func (c *Client) store(key string, p []string) {
	c.mu.Lock()
	c.cache[key] = entry{Platforms: p, Fetched: time.Now().Unix()}
	c.dirty = true
	c.mu.Unlock()
}

// Ping validates the API key.
func (c *Client) Ping(ctx context.Context, apiKey string) error {
	_, _, err := c.http.Get(ctx, "https://api.themoviedb.org/3/configuration?api_key="+apiKey, nil)
	return err
}

// Flush persists the cache if it changed. Call once at the end of a scan.
func (c *Client) Flush() error {
	c.mu.Lock()
	if !c.dirty {
		c.mu.Unlock()
		return nil
	}
	data, err := json.Marshal(c.cache)
	c.dirty = false
	c.mu.Unlock()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(c.cachePath), 0o755); err != nil {
		return err
	}
	tmp := c.cachePath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, c.cachePath)
}
