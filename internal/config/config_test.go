package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestYAMLMigration(t *testing.T) {
	dir := t.TempDir()
	yml := `# legacy
radarrUrl: "192.168.1.100:7878"
radarrApiKey: abc # comment
ownerUser: 1000
genreMapping:
  Science Fiction:
    enabled: true
    folder: "Sci-Fi"
  'Action':
    enabled: yes
    folder: Action
studioMapping: {}
autoSync:
  enabled: true
  cronSchedule: "0 */6 * * *"
`
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(yml), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_DIR", dir)
	s, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	c := s.Get()
	if c.RadarrURL != "http://192.168.1.100:7878" || c.RadarrAPIKey != "abc" || c.OwnerUser != "1000" {
		t.Fatalf("scalars: %+v", c)
	}
	if e := c.GenreMapping["Science Fiction"]; !e.Enabled || e.Folder != "Sci-Fi" {
		t.Fatalf("mapping: %+v", c.GenreMapping)
	}
	if !c.GenreMapping["Action"].Enabled || !c.AutoSync.Enabled {
		t.Fatalf("bools: %+v", c)
	}
	if _, err := os.Stat(filepath.Join(dir, "config.json")); err != nil {
		t.Fatal("config.json not written by migration")
	}
	if c.Cleanup.Mode != CleanupManual || !c.Cleanup.Quarantine {
		t.Fatalf("cleanup defaults: %+v", c.Cleanup)
	}
}

func TestValidateRejectsDangerousFolders(t *testing.T) {
	c := Defaults()
	for _, bad := range []string{"../x", "a/b", "A trier", TrashDirName, ".."} {
		c.GenreMapping = map[string]MappingEntry{"X": {Enabled: true, Folder: bad}}
		if err := c.Validate(); err == nil {
			t.Errorf("folder %q accepted", bad)
		}
	}
	c.GenreMapping = map[string]MappingEntry{"X": {Enabled: true, Folder: "Science-fiction"}}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestUpdatePersistsAndEnvWins(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CONFIG_DIR", dir)
	t.Setenv("RADARR_URL", "http://env:7878")
	s, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update(func(c *Config) { c.Cleanup.Mode = CleanupAuto; c.Workers = 999 }); err != nil {
		t.Fatal(err)
	}
	s2, _ := Load("")
	c := s2.Get()
	if c.Cleanup.Mode != CleanupAuto || c.Workers != 64 || c.RadarrURL != "http://env:7878" {
		t.Fatalf("got %+v", c)
	}
}
