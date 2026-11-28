package radarr

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/leof28/hardlinkerr/internal/httpx"
)

// Movie is a subset of the Radarr movie payload.
type Movie struct {
	ID            int       `json:"id"`
	Title         string    `json:"title"`
	Year          int       `json:"year"`
	OriginalTitle string    `json:"originalTitle"`
	Path          string    `json:"path"`
	HasFile       bool      `json:"hasFile"`
	Studio        string    `json:"studio"`
	TMDBID        int       `json:"tmdbId"`
	Added         string    `json:"added"`
	Genres        []Genre   `json:"genres"`
	Images        []Image   `json:"images"`
	MovieFile     MovieFile `json:"movieFile"`
}

// Genre can be a string or object in Radarr JSON.
type Genre struct {
	Name string
}

func (g *Genre) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		return json.Unmarshal(b, &g.Name)
	}
	var obj struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(b, &obj); err != nil {
		return err
	}
	g.Name = obj.Name
	return nil
}

// Image is a Radarr image entry.
type Image struct {
	CoverType string `json:"coverType"`
	RemoteURL string `json:"remoteUrl"`
}

// MovieFile holds file metadata.
type MovieFile struct {
	Size         int64  `json:"size"`
	RelativePath string `json:"relativePath"`
}

// Client talks to Radarr API v3.
type Client struct {
	base   string
	apiKey string
	http   *httpx.Client
}

// New creates a Radarr client.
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

// Movies fetches all movies.
func (c *Client) Movies(ctx context.Context) ([]Movie, error) {
	if c.base == "" || c.apiKey == "" {
		return nil, fmt.Errorf("radarr url/api key not configured")
	}
	body, _, err := c.http.Get(ctx, c.base+"/api/v3/movie", map[string]string{
		"X-Api-Key": c.apiKey,
	})
	if err != nil {
		return nil, err
	}
	var movies []Movie
	if err := json.Unmarshal(body, &movies); err != nil {
		return nil, fmt.Errorf("decode movies: %w", err)
	}
	return movies, nil
}

// FolderName returns the basename of the movie path.
func (m Movie) FolderName() string {
	return filepath.Base(strings.ReplaceAll(m.Path, "\\", "/"))
}

// GenreNames returns genre name strings.
func (m Movie) GenreNames() []string {
	out := make([]string, 0, len(m.Genres))
	for _, g := range m.Genres {
		if g.Name != "" {
			out = append(out, g.Name)
		}
	}
	return out
}

// PosterURL returns the remote poster URL if present.
func (m Movie) PosterURL() string {
	for _, img := range m.Images {
		if img.CoverType == "poster" && img.RemoteURL != "" {
			return img.RemoteURL
		}
	}
	return ""
}

// OfficialFileName returns the basename of the official movie file.
func (m Movie) OfficialFileName() string {
	if m.MovieFile.RelativePath == "" {
		return ""
	}
	return filepath.Base(strings.ReplaceAll(m.MovieFile.RelativePath, "\\", "/"))
}

// Ping checks connectivity and credentials, returning the Radarr version.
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

// Year-less display title helper.
func (m Movie) DisplayTitle() string {
	if m.Year > 0 {
		return fmt.Sprintf("%s (%d)", m.Title, m.Year)
	}
	return m.Title
}
