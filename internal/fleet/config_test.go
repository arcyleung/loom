package fleet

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

func TestLoadDotEnv(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	if err := os.WriteFile(path, []byte("# comment\nLOOM_TEST_TOKEN=from-file\nQUOTED=\"hello world\"\nexport SINGLE='value'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_TEST_TOKEN", "from-process")
	if err := LoadDotEnv(path); err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv("LOOM_TEST_TOKEN"); got != "from-process" {
		t.Fatalf("process environment was overwritten: %q", got)
	}
	if got := os.Getenv("QUOTED"); got != "hello world" {
		t.Fatalf("quoted value = %q", got)
	}
	if got := os.Getenv("SINGLE"); got != "value" {
		t.Fatalf("single quoted value = %q", got)
	}
}
