package server

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestIndexScriptParses syntax-checks the inline UI script with node, when
// node is installed, since the script is embedded in a Go string.
func TestIndexScriptParses(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	i := strings.Index(indexPage, "<script>") + len("<script>")
	j := i + strings.Index(indexPage[i:], "</script>")
	path := filepath.Join(t.TempDir(), "index.js")
	if err := os.WriteFile(path, []byte(indexPage[i:j]), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(node, "--check", path).CombinedOutput(); err != nil {
		t.Fatalf("inline script does not parse: %v\n%s", err, out)
	}
}
