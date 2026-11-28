package jellystat

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/leof28/hardlinkerr/internal/httpx"
)

var yearSuffix = regexp.MustCompile(`\s*\(\d{4}\)$`)

// Client talks to Jellystat.
type Client struct {
	base   string
	apiKey string
	http   *httpx.Client
}

// New creates a Jellystat client.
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

// PlaybackHistory returns map[titleLower] -> list of watch date strings (movies only).
func (c *Client) PlaybackHistory(ctx context.Context) (map[string][]string, error) {
	out := map[string][]string{}
	if c.base == "" || c.apiKey == "" {
		return out, nil
	}
	body, _, err := c.http.Get(ctx, c.base+"/api/getItemsPlaybackActivity", map[string]string{
		"api-key": c.apiKey,
	})
	if err != nil {
		return out, err
	}

	var items []map[string]any
	if err := json.Unmarshal(body, &items); err != nil {
		var wrapped map[string]json.RawMessage
		if err2 := json.Unmarshal(body, &wrapped); err2 != nil {
			return out, err
		}
		for _, key := range []string{"data", "results"} {
			if raw, ok := wrapped[key]; ok {
				_ = json.Unmarshal(raw, &items)
				break
			}
		}
	}

	for _, item := range items {
		name := firstString(item, "NomElement", "ItemName", "Name", "EpisodeName")
		dateStr := firstString(item, "ActivityDateInserted", "DateEcoute", "Date", "PlaybackStart")
		itemType := strings.ToLower(firstString(item, "Type", "ItemType", "MediaType"))
		if name == "" {
			continue
		}
		if strings.Contains(itemType, "episode") || strings.Contains(itemType, "series") {
			continue
		}
		clean := strings.ToLower(strings.TrimSpace(yearSuffix.ReplaceAllString(name, "")))
		raw := strings.ToLower(name)
		out[clean] = append(out[clean], dateStr)
		if raw != clean {
			out[raw] = append(out[raw], dateStr)
		}
	}
	return out, nil
}

func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			if s, ok := v.(string); ok && s != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

// Ping checks connectivity by fetching the playback activity endpoint.
func (c *Client) Ping(ctx context.Context) error {
	if c.base == "" || c.apiKey == "" {
		return fmt.Errorf("URL ou clé API manquante")
	}
	_, _, err := c.http.Get(ctx, c.base+"/api/getItemsPlaybackActivity", map[string]string{"api-key": c.apiKey})
	return err
}
