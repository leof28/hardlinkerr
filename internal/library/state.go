package library

import (
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
)

const stateFile = "state.json.gz"

// SaveIndex persists the index (gzip JSON, atomic rename).
func SaveIndex(configDir string, ix *Index) error {
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		return err
	}
	path := filepath.Join(configDir, stateFile)
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	zw, _ := gzip.NewWriterLevel(f, gzip.BestSpeed)
	if err := json.NewEncoder(zw).Encode(ix); err != nil {
		zw.Close()
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := zw.Close(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

// LoadIndex reads a persisted index; returns nil when none exists or it is unreadable.
func LoadIndex(configDir string) *Index {
	f, err := os.Open(filepath.Join(configDir, stateFile))
	if err != nil {
		return nil
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return nil
	}
	defer zr.Close()
	ix := NewIndex()
	if err := json.NewDecoder(zr).Decode(ix); err != nil {
		return nil
	}
	if ix.Movies == nil || ix.Sources == nil || ix.Targets == nil {
		return nil
	}
	return ix
}
