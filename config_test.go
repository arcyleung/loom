package loom

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadConfigStructuredSites(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hosts.yaml")
	if err := os.WriteFile(path, []byte("sites:\n  - id: local\n    host: 127.0.0.1\n    user: root\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Sites) != 1 || cfg.Sites[0].Port != 22 || cfg.Sites[0].Name != "local" {
		t.Fatalf("unexpected config: %#v", cfg)
	}
}

func TestLoadConfigRejectsUnknownFieldsAndDuplicateIDs(t *testing.T) {
	dir := t.TempDir()
	unknown := filepath.Join(dir, "unknown.yaml")
	if err := os.WriteFile(unknown, []byte("sites:\n  - id: a\n    host: h\n    user: u\n    typo: true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(unknown); err == nil {
		t.Fatal("expected unknown field error")
	}
	duplicate := filepath.Join(dir, "duplicate.yaml")
	if err := os.WriteFile(duplicate, []byte("sites:\n  - id: a\n    host: h\n    user: u\n  - id: a\n    host: h2\n    user: u\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(duplicate); err == nil {
		t.Fatal("expected duplicate id error")
	}
}
