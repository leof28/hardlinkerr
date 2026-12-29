// Package tracearr reads movie watch history from Tracearr's public API (v2).
package tracearr

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/leof28/hardlinkerr/internal/httpx"
)

// Client talks to the Tracearr public API.
type Client struct {
	base   string
	apiKey string
	http   *httpx.Client
}

// New creates a client. apiKey is the "trr_pub_…" token from Settings → Data & API.
func New(baseURL, apiKey string) *Client {
	// The public API allows 240 requests/minute by default: stay below.
	return &Client{
		base:   strings.TrimRight(baseURL, "/"),
		apiKey: strings.TrimSpace(apiKey),
		http:   httpx.New(30 * time.Second).WithRateLimit(300 * time.Millisecond),
	}
}

func (c *Client) get(ctx context.Context, path string, q url.Values, out any) error {
	if c.base == "" || c.apiKey == "" {
		return fmt.Errorf("URL ou clé API manquante")
	}
	u := c.base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	body, _, err := c.http.Get(ctx, u, map[string]string{"Authorization": "Bearer " + c.apiKey})
	if err != nil {
		return err
	}
	return json.Unmarshal(body, out)
}

// Play is one resume chain (a viewing session, possibly paused and resumed).
type Play struct {
	ID              string  `json:"id"`
	MediaType       string  `json:"media_type"`
	Title           string  `json:"media_title"`
	Year            int     `json:"year"`
	TMDBID          int     `json:"tmdb_id"`
	IMDBID          string  `json:"imdb_id"`
	State           string  `json:"state"`
	DurationMs      int64   `json:"duration_ms"`       // time actually watched
	ProgressMs      int64   `json:"progress_ms"`       // last position
	TotalDurationMs int64   `json:"total_duration_ms"` // movie length
	Percent         float64 `json:"percent_complete"`
	StartedAt       string  `json:"started_at"`
	StoppedAt       string  `json:"stopped_at"`
	Watched         bool    `json:"watched"`
	Device          string  `json:"device"`
	Player          string  `json:"player"`
	Platform        string  `json:"platform"`
	User            struct {
		ID       string `json:"id"`
		Username string `json:"username"`
	} `json:"user"`
}

type cursorMeta struct {
	NextCursor *string `json:"nextCursor"`
}

// MovieHistory returns every movie play started at or after since (zero = all history).
func (c *Client) MovieHistory(ctx context.Context, since time.Time) ([]Play, error) {
	var out []Play
	q := url.Values{"media_type": {"movie"}, "pageSize": {"100"}}
	if !since.IsZero() {
		q.Set("since", since.UTC().Format(time.RFC3339))
	}
	for page := 0; page < 2000; page++ {
		var resp struct {
			Data []Play     `json:"data"`
			Meta cursorMeta `json:"meta"`
		}
		if err := c.get(ctx, "/api/v2/public/history", q, &resp); err != nil {
			return out, err
		}
		out = append(out, resp.Data...)
		if resp.Meta.NextCursor == nil || *resp.Meta.NextCursor == "" || len(resp.Data) == 0 {
			return out, nil
		}
		q.Set("cursor", *resp.Meta.NextCursor)
	}
	return out, nil
}

// Account is a per-server account behind a Tracearr identity.
type Account struct {
	ServerType     string `json:"server_type"`
	ExternalUserID string `json:"external_user_id"` // Jellyfin user GUID
	Username       string `json:"username"`
}

// Identity is a Tracearr user (one person, possibly several server accounts).
type Identity struct {
	ID           string    `json:"id"`
	Username     string    `json:"username"`
	IdentityName string    `json:"identity_name"`
	Email        string    `json:"email"`
	Accounts     []Account `json:"accounts"`
}

// DisplayName returns the friendliest name.
func (i Identity) DisplayName() string {
	if i.IdentityName != "" {
		return i.IdentityName
	}
	return i.Username
}

// Users returns every identity.
func (c *Client) Users(ctx context.Context) ([]Identity, error) {
	var out []Identity
	q := url.Values{"pageSize": {"100"}, "include_removed": {"true"}}
	for page := 0; page < 200; page++ {
		var resp struct {
			Data []Identity `json:"data"`
			Meta cursorMeta `json:"meta"`
		}
		if err := c.get(ctx, "/api/v2/public/users", q, &resp); err != nil {
			return out, err
		}
		out = append(out, resp.Data...)
		if resp.Meta.NextCursor == nil || *resp.Meta.NextCursor == "" || len(resp.Data) == 0 {
			return out, nil
		}
		q.Set("cursor", *resp.Meta.NextCursor)
	}
	return out, nil
}

// Ping checks the URL and token.
func (c *Client) Ping(ctx context.Context) error {
	var resp map[string]any
	return c.get(ctx, "/api/v2/public/history", url.Values{"pageSize": {"1"}}, &resp)
}
