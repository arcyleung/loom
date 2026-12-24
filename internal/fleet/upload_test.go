package fleet

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestSanitizeUploadName(t *testing.T) {
	for _, ok := range []string{"notes.txt", "a b.txt", "it's \"quoted\".md", ".env", "-rf", "ünïcode.png", "$(reboot)", strings.Repeat("x", MaxUploadNameBytes)} {
		if got, err := SanitizeUploadName(ok); err != nil || got != ok {
			t.Errorf("SanitizeUploadName(%q) = %q, %v", ok, got, err)
		}
	}
	for _, bad := range []string{"", ".", "..", " ", "../x", "a/b", `a\b`, "/etc/passwd", "a\nb", "a\x00b", "a\tb", "\x7f", "bad\xffutf8", strings.Repeat("x", MaxUploadNameBytes+1)} {
		if _, err := SanitizeUploadName(bad); err == nil {
			t.Errorf("SanitizeUploadName(%q) accepted", bad)
		}
	}
}

func TestSCPArgs(t *testing.T) {
	files := []UploadFile{{Name: "a b", LocalPath: "/tmp/stage/0"}, {Name: "c", LocalPath: "/tmp/stage/1"}}
	site := Site{ID: "s", Host: "10.0.0.1", User: "root", Port: 2222, IdentityFile: "/k/id", KnownHostsFile: "/k/known"}
	got := strings.Join(scpArgs(site, "/run/loom", "/tmp/loom-upload.abcdefghij", files), " ")
	for _, want := range []string{"-q -B ", "-o BatchMode=yes", "-o StrictHostKeyChecking=yes", "-o ControlPath=/run/loom/cm-%C", "-i /k/id", "-o UserKnownHostsFile=/k/known", "-P 2222", "-- /tmp/stage/0 /tmp/stage/1 root@10.0.0.1:/tmp/loom-upload.abcdefghij/"} {
		if !strings.Contains(got, want) {
			t.Errorf("scp args %q missing %q", got, want)
		}
	}
	if strings.Contains(got, "a b") {
		t.Errorf("client file name leaked into scp args: %q", got)
	}
	v6 := strings.Join(scpArgs(Site{Host: "fe80::1", User: "u", Port: 22}, "", "/tmp/x", files[:1]), " ")
	if !strings.HasSuffix(v6, "u@[fe80::1]:/tmp/x/") || strings.Contains(v6, "-P") || strings.Contains(v6, "ControlPath") {
		t.Errorf("ipv6 / default port args: %q", v6)
	}
}

func TestRemoteCommandsQuote(t *testing.T) {
	dir := "/home/u/it's a $(dir)"
	mk := remoteMkTempCommand(dir)
	if !strings.Contains(mk, `[ ! -d '/home/u/it'\''s a $(dir)' ]`) {
		t.Errorf("mktemp command does not quote the dir: %s", mk)
	}
	script := remotePlaceScript("/tmp/loom-upload.abcdefghij", dir, []string{"x'; rm -rf ~; '"})
	if !strings.Contains(script, `put 0 '/home/u/it'\''s a $(dir)/x'\''; rm -rf ~; '\'''`) {
		t.Errorf("place script does not quote the destination:\n%s", script)
	}
	for _, tmp := range []string{"/tmp/loom-upload.abcdefghij", "/tmp/loom-upload.ABC0123456"} {
		if !remoteTempPattern.MatchString(tmp) {
			t.Errorf("valid temp dir %q rejected", tmp)
		}
	}
	for _, tmp := range []string{"", "/tmp/loom-upload.abc def ghi", "/tmp/loom-upload.abcdefghij\n", "/var/tmp/x", "/tmp/loom-upload.abc;rm -rf"} {
		if remoteTempPattern.MatchString(tmp) {
			t.Errorf("bad temp dir %q accepted", tmp)
		}
	}
}

func TestParsePlaceOutput(t *testing.T) {
	files := []UploadFile{{Name: "a", Size: 1}, {Name: "b", Size: 2}, {Name: "c", Size: 3}, {Name: "d", Size: 4}}
	got := parsePlaceOutput("0 ok\n1 exists\n2 error write failed\n9 ok\nnoise\n", files)
	want := []string{UploadOK, UploadExists, UploadFailed, UploadFailed}
	for i, r := range got {
		if r.Status != want[i] || r.Name != files[i].Name || r.Size != files[i].Size {
			t.Errorf("result %d = %#v, want status %s", i, r, want[i])
		}
	}
	if got[2].Error != "write failed" || got[3].Error == "" || got[0].Error != "" {
		t.Errorf("errors: %#v", got)
	}
}

// localRunner runs "remote" commands with the local sh.
type localRunner struct{}

func (localRunner) Run(ctx context.Context, _ Site, cmd string) ([]byte, error) {
	out, err := exec.CommandContext(ctx, "sh", "-c", cmd).Output()
	if ee, ok := err.(*exec.ExitError); ok {
		return nil, &runError{string(ee.Stderr)}
	}
	return out, err
}

type runError struct{ s string }

func (e *runError) Error() string { return "ssh: " + strings.TrimSpace(e.s) }

// TestSCPCopierLocal runs the whole copy against the local machine: the
// "remote" commands run in sh and a fake scp copies into the remote temp dir.
func TestSCPCopierLocal(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	tmp := t.TempDir()
	fakeSCP := filepath.Join(tmp, "scp")
	// The last argument is user@host:/dir/; copy every local file after "--".
	script := "#!/bin/sh\nfor last; do :; done\ndest=${last#*:}\necho \"$dest\" > \"$0.dest\"\nseen=\nfor a; do if [ \"$seen\" = 1 ] && [ \"$a\" != \"$last\" ]; then cp \"$a\" \"$dest\" || exit 1; fi; [ \"$a\" = -- ] && seen=1; done\nexit 0\n"
	if err := os.WriteFile(fakeSCP, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	stage, cwd := filepath.Join(tmp, "stage"), filepath.Join(tmp, "it's a cwd")
	for _, d := range []string{stage, cwd} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(cwd, "exists.txt"), []byte("keep me"), 0o644); err != nil {
		t.Fatal(err)
	}
	contents := map[string]string{"new file.txt": "hello", "exists.txt": "clobber", "q'uote $(x).md": "quoted", "empty": ""}
	order := []string{"new file.txt", "exists.txt", "q'uote $(x).md", "empty"}
	var files []UploadFile
	for i, name := range order {
		p := filepath.Join(stage, strconv.Itoa(i))
		if err := os.WriteFile(p, []byte(contents[name]), 0o600); err != nil {
			t.Fatal(err)
		}
		files = append(files, UploadFile{Name: name, LocalPath: p, Size: int64(len(contents[name]))})
	}
	c := SCPCopier{Runner: localRunner{}, Binary: fakeSCP}
	res, err := c.Upload(context.Background(), Site{ID: "local", Host: "h", User: "u", Port: 22}, cwd, files)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{UploadOK, UploadExists, UploadOK, UploadOK}
	for i, r := range res {
		if r.Status != want[i] {
			t.Errorf("%s: %#v, want %s", order[i], r, want[i])
		}
	}
	for name, body := range map[string]string{"new file.txt": "hello", "exists.txt": "keep me", "q'uote $(x).md": "quoted", "empty": ""} {
		if b, err := os.ReadFile(filepath.Join(cwd, name)); err != nil || string(b) != body {
			t.Errorf("%s = %q, %v; want %q", name, b, err, body)
		}
	}
	// The remote temp dir is removed by the place script.
	dest, err := os.ReadFile(fakeSCP + ".dest")
	if err != nil || !strings.HasPrefix(string(dest), "/tmp/loom-upload.") {
		t.Fatalf("fake scp dest %q, %v", dest, err)
	}
	if _, err := os.Stat(strings.TrimSpace(string(dest))); !os.IsNotExist(err) {
		t.Errorf("remote temp dir %s left behind: %v", dest, err)
	}
	if err := os.Remove(fakeSCP + ".dest"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Upload(context.Background(), Site{ID: "local"}, filepath.Join(tmp, "missing"), files); !errors.Is(err, ErrUploadDirMissing) || !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("missing dir: %v", err)
	}
	if _, err := os.Stat(fakeSCP + ".dest"); !os.IsNotExist(err) {
		t.Errorf("scp ran for a missing target dir: %v", err)
	}
	if _, err := c.Upload(context.Background(), Site{ID: "local"}, "relative/dir", files); err == nil {
		t.Error("relative dir accepted")
	}
}
