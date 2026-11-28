package ignore

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
)

// List holds ignored movies and series folder names.
type List struct {
	Series []string `json:"series"`
	Movies []string `json:"movies"`
}

// Store persists ignored.json.
type Store struct {
	path string
	mu   sync.Mutex
}

// New opens (or creates) an ignore store under configDir.
func New(configDir string) *Store {
	return &Store{path: filepath.Join(configDir, "ignored.json")}
}

// Load reads the ignore list.
func (s *Store) Load() List {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, err := os.ReadFile(s.path)
	if err != nil {
		return List{Series: []string{}, Movies: []string{}}
	}
	var list List
	if err := json.Unmarshal(data, &list); err != nil {
		return List{Series: []string{}, Movies: []string{}}
	}
	if list.Series == nil {
		list.Series = []string{}
	}
	if list.Movies == nil {
		list.Movies = []string{}
	}
	return list
}

// Save writes the ignore list.
func (s *Store) Save(list List) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(s.path, data, 0o644)
}

// Add appends a name to series or movies.
func (s *Store) Add(kind, name string) (List, error) {
	list := s.Load()
	switch kind {
	case "series":
		if !contains(list.Series, name) {
			list.Series = append(list.Series, name)
		}
	case "movies":
		if !contains(list.Movies, name) {
			list.Movies = append(list.Movies, name)
		}
	default:
		return list, nil
	}
	return list, s.Save(list)
}

// Remove deletes a name from series or movies.
func (s *Store) Remove(kind, name string) (List, error) {
	list := s.Load()
	switch kind {
	case "series":
		list.Series = remove(list.Series, name)
	case "movies":
		list.Movies = remove(list.Movies, name)
	}
	return list, s.Save(list)
}

func contains(ss []string, v string) bool {
	for _, s := range ss {
		if s == v {
			return true
		}
	}
	return false
}

func remove(ss []string, v string) []string {
	out := ss[:0]
	for _, s := range ss {
		if s != v {
			out = append(out, s)
		}
	}
	return out
}
