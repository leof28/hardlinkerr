// Package activity keeps the user-facing activity journal (last 1000 entries).
package activity

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Levels.
const (
	Info    = "info"
	Success = "success"
	Warning = "warning"
	Error   = "error"
)

// Entry is one journal line.
type Entry struct {
	Timestamp string         `json:"timestamp"`
	Level     string         `json:"level"`
	Category  string         `json:"category"`
	Message   string         `json:"message"`
	Details   map[string]any `json:"details,omitempty"`
}

// Time parses the timestamp.
func (e Entry) Time() time.Time {
	t, _ := time.Parse(time.RFC3339Nano, e.Timestamp)
	return t
}

const max = 1000

// Store is an in-memory journal persisted to logs.json.
type Store struct {
	path string
	mu   sync.Mutex
	logs []Entry
}

// New loads (or creates) the journal under configDir.
func New(configDir string) *Store {
	s := &Store{path: filepath.Join(configDir, "logs.json")}
	if data, err := os.ReadFile(s.path); err == nil {
		_ = json.Unmarshal(data, &s.logs)
	}
	return s
}

// Add appends an entry.
func (s *Store) Add(level, category, message string, details map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logs = append(s.logs, Entry{
		Timestamp: time.Now().Format(time.RFC3339Nano),
		Level:     level, Category: category, Message: message, Details: details,
	})
	if len(s.logs) > max {
		s.logs = append([]Entry(nil), s.logs[len(s.logs)-max:]...)
	}
	s.persist()
}

func (s *Store) persist() {
	data, err := json.Marshal(s.logs)
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(s.path), 0o755)
	tmp := s.path + ".tmp"
	if os.WriteFile(tmp, data, 0o644) == nil {
		_ = os.Rename(tmp, s.path)
	}
}

// List returns entries, most recent first, optionally filtered.
func (s *Store) List(level, category string, limit int) []Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit <= 0 || limit > max {
		limit = 200
	}
	out := make([]Entry, 0, limit)
	for i := len(s.logs) - 1; i >= 0 && len(out) < limit; i-- {
		e := s.logs[i]
		if (level == "" || e.Level == level) && (category == "" || e.Category == category) {
			out = append(out, e)
		}
	}
	return out
}

// Clear empties the journal.
func (s *Store) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logs = nil
	s.persist()
}
