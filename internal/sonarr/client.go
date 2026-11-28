package sonarr

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/leof28/hardlinkerr/internal/httpx"
)

// Series is a subset of Sonarr series payload.
type Series struct {
	ID         int        `json:"id"`
	Title      string     `json:"title"`
	Path       string     `json:"path"`
	Monitored  bool       `json:"monitored"`
	Statistics Statistics `json:"statistics"`
}

// Statistics holds episode file counts.
type Statistics struct {
	EpisodeFileCount int `json:"episodeFileCount"`
}

// QueueItem is a download queue entry.
type QueueItem struct {
	SeriesID int     `json:"seriesId"`
	Series   *Series `json:"series"`
}

// Client talks to Sonarr API v3.
type Client struct {
	base   string
	apiKey string
	http   *httpx.Client
}

// New creates a Sonarr client.
func New(baseURL, apiKey string, httpClient *httpx.Client) *Client {
	if httpClient == nil {
		httpClient = httpx.New(0)
	}
	return &Client{
		base:   strings.TrimRight(baseURL, "/"),
		apiKey: apiKey,
		http:   httpClient,
	}
}

// AllSeries fetches all series.
func (c *Client) AllSeries(ctx context.Context) ([]Series, error) {
	if c.base == "" || c.apiKey == "" {
		return nil, fmt.Errorf("sonarr url/api key not configured")
	}
	body, _, err := c.http.Get(ctx, c.base+"/api/v3/series", map[string]string{
		"X-Api-Key": c.apiKey,
	})
	if err != nil {
		return nil, err
	}
	var list []Series
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, fmt.Errorf("decode series: %w", err)
	}
	return list, nil
}

// ActiveSeriesIDs returns series IDs currently in the download queue.
func (c *Client) ActiveSeriesIDs(ctx context.Context) (map[int]struct{}, error) {
	out := map[int]struct{}{}
	if c.base == "" || c.apiKey == "" {
		return out, nil
	}
	url := fmt.Sprintf("%s/api/v3/queue?pageSize=1000", c.base)
	body, _, err := c.http.Get(ctx, url, map[string]string{
		"X-Api-Key": c.apiKey,
	})
	if err != nil {
		return out, err
	}
	var wrapped struct {
		Records []QueueItem `json:"records"`
	}
	if err := json.Unmarshal(body, &wrapped); err == nil && wrapped.Records != nil {
		for _, item := range wrapped.Records {
			id := item.SeriesID
			if id == 0 && item.Series != nil {
				id = item.Series.ID
			}
			if id != 0 {
				out[id] = struct{}{}
			}
		}
		return out, nil
	}
	var flat []QueueItem
	if err := json.Unmarshal(body, &flat); err != nil {
		return out, nil
	}
	for _, item := range flat {
		id := item.SeriesID
		if id == 0 && item.Series != nil {
			id = item.Series.ID
		}
		if id != 0 {
			out[id] = struct{}{}
		}
	}
	return out, nil
}

// FolderName extracts the series folder basename.
func (s Series) FolderName() string {
	p := strings.ReplaceAll(s.Path, "\\", "/")
	return filepath.Base(strings.TrimRight(p, "/"))
}

// Ping checks connectivity and credentials, returning the Sonarr version.
func (c *Client) Ping(ctx context.Context) (string, error) {
	if c.base == "" || c.apiKey == "" {
		return "", fmt.Errorf("URL ou clé API manquante")
	}
	body, _, err := c.http.Get(ctx, c.base+"/api/v3/system/status", map[string]string{"X-Api-Key": c.apiKey})
	if err != nil {
		return "", err
	}
	var st struct {
		Version string `json:"version"`
	}
	_ = json.Unmarshal(body, &st)
	return st.Version, nil
}
