// Package seerr reads movie requests from Jellyseerr / Overseerr / Seerr (API v1).
package seerr

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/leof28/hardlinkerr/internal/httpx"
)

// Client talks to the Seerr API.
type Client struct {
	base   string
	apiKey string
	http   *httpx.Client
}

// New creates a client.
func New(baseURL, apiKey string) *Client {
	return &Client{base: strings.TrimRight(baseURL, "/"), apiKey: strings.TrimSpace(apiKey), http: httpx.New(30 * time.Second)}
}

// User is the requester.
type User struct {
	ID               int    `json:"id"`
	Email            string `json:"email"`
	Username         string `json:"username"`
	DisplayName      string `json:"displayName"`
	JellyfinUsername string `json:"jellyfinUsername"`
	JellyfinUserID   string `json:"jellyfinUserId"`
	PlexUsername     string `json:"plexUsername"`
}

// Name returns the friendliest name.
func (u User) Name() string {
	for _, s := range []string{u.DisplayName, u.Username, u.JellyfinUsername, u.PlexUsername, u.Email} {
		if s != "" {
			return s
		}
	}
	return fmt.Sprintf("utilisateur %d", u.ID)
}

// Request is one movie request.
type Request struct {
	ID        int    `json:"id"`
	Status    int    `json:"status"` // 1 pending, 2 approved, 3 declined
	CreatedAt string `json:"createdAt"`
	Media     struct {
		TMDBID    int    `json:"tmdbId"`
		MediaType string `json:"mediaType"`
	} `json:"media"`
	RequestedBy User `json:"requestedBy"`
}

// MovieRequests returns every movie request.
func (c *Client) MovieRequests(ctx context.Context) ([]Request, error) {
	if c.base == "" || c.apiKey == "" {
		return nil, fmt.Errorf("URL ou clé API manquante")
	}
	var out []Request
	const take = 100
	for skip := 0; skip < 100000; skip += take {
		q := url.Values{"take": {strconv.Itoa(take)}, "skip": {strconv.Itoa(skip)}, "filter": {"all"}, "mediaType": {"movie"}, "sort": {"added"}}
		body, _, err := c.http.Get(ctx, c.base+"/api/v1/request?"+q.Encode(), map[string]string{"X-Api-Key": c.apiKey})
		if err != nil {
			return out, err
		}
		var resp struct {
			PageInfo struct {
				Pages int `json:"pages"`
			} `json:"pageInfo"`
			Results []Request `json:"results"`
		}
		if err := json.Unmarshal(body, &resp); err != nil {
			return out, err
		}
		out = append(out, resp.Results...)
		if len(resp.Results) < take {
			return out, nil
		}
	}
	return out, nil
}

// Ping checks the URL and API key.
func (c *Client) Ping(ctx context.Context) (string, error) {
	if c.base == "" || c.apiKey == "" {
		return "", fmt.Errorf("URL ou clé API manquante")
	}
	body, _, err := c.http.Get(ctx, c.base+"/api/v1/settings/main", map[string]string{"X-Api-Key": c.apiKey})
	if err != nil {
		return "", err
	}
	var st struct {
		ApplicationTitle string `json:"applicationTitle"`
	}
	_ = json.Unmarshal(body, &st)
	if st.ApplicationTitle == "" {
		st.ApplicationTitle = "Jellyseerr"
	}
	return st.ApplicationTitle, nil
}
