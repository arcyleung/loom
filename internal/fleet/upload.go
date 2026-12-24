package fleet

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// File upload: the head stages dropped files in a private local temp dir, then
// SCPCopier copies them into an agent's working directory on its site.
//
// The remote side never overwrites anything. scp only ever writes into a fresh
// remote mktemp dir whose path is checked to contain no shell metacharacters
// (so it is safe for both the SFTP and the legacy scp protocol); a shell
// script then creates each destination with noclobber (O_EXCL) and fills it
// from the staged copy, and always removes the remote temp dir.

// MaxUploadNameBytes caps an uploaded file name (most filesystems allow 255).
const MaxUploadNameBytes = 255

// UploadFile is one file staged on the head.
type UploadFile struct {
	Name      string // sanitized base name used on the remote side
	LocalPath string
	Size      int64
}

// Upload statuses.
const (
	UploadOK     = "uploaded"
	UploadExists = "exists"
	UploadFailed = "error"
)

// UploadResult is the outcome for one file.
type UploadResult struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
}

// Copier copies staged files into dir on site without overwriting existing
// files. A returned error means no file was placed; per-file failures are
// reported in the results.
type Copier interface {
	Upload(ctx context.Context, site Site, dir string, files []UploadFile) ([]UploadResult, error)
}

// SanitizeUploadName validates a client-supplied file name. Only a plain base
// name is accepted: no path separators, no "." or "..", no control
// characters, valid UTF-8 and at most MaxUploadNameBytes bytes.
func SanitizeUploadName(name string) (string, error) {
	switch {
	case name == "":
		return "", fmt.Errorf("empty file name")
	case name == "." || name == "..":
		return "", fmt.Errorf("invalid file name %q", name)
	case len(name) > MaxUploadNameBytes:
		return "", fmt.Errorf("file name longer than %d bytes", MaxUploadNameBytes)
	case !utf8.ValidString(name):
		return "", fmt.Errorf("file name is not valid UTF-8")
	case strings.ContainsAny(name, `/\`):
		return "", fmt.Errorf("file name must not contain path separators")
	case strings.IndexFunc(name, unicode.IsControl) >= 0:
		return "", fmt.Errorf("file name must not contain control characters")
	case strings.TrimSpace(name) == "":
		return "", fmt.Errorf("blank file name")
	}
	return name, nil
}

// remoteTempPattern is what remoteMkTempCommand prints; anything else is
// rejected before the path is handed to scp.
var remoteTempPattern = regexp.MustCompile(`^/tmp/loom-upload\.[A-Za-z0-9]{10}$`)

// ErrUploadDirMissing is matched (errors.Is) by a Copier error meaning the
// target directory does not exist on the site; nothing was copied.
var ErrUploadDirMissing = errors.New(dirMissingMessage)

const dirMissingMessage = "target directory does not exist"

type uploadDirMissingError struct{ err error }

func (e uploadDirMissingError) Error() string        { return e.err.Error() }
func (e uploadDirMissingError) Unwrap() error        { return e.err }
func (e uploadDirMissingError) Is(target error) bool { return target == ErrUploadDirMissing }

// remoteMkTempCommand checks that dir is a writable directory and prints a
// fresh private temp dir.
func remoteMkTempCommand(dir string) string {
	q := ShellQuote(dir)
	return "if [ ! -d " + q + " ]; then echo '" + dirMissingMessage + "' >&2; exit 3; fi; " +
		"if [ ! -w " + q + " ]; then echo 'target directory is not writable' >&2; exit 3; fi; " +
		"umask 077 && mktemp -d /tmp/loom-upload.XXXXXXXXXX"
}

// remotePlaceScript moves the staged files tmp/0..n-1 to dir/<name> without
// overwriting, prints "<index> ok|exists|error <msg>" per file and removes tmp.
// The new files get the remote user's default umask.
func remotePlaceScript(tmp, dir string, names []string) string {
	var b strings.Builder
	b.WriteString("t=" + ShellQuote(tmp) + "\n")
	b.WriteString("trap 'rm -rf -- \"$t\"' EXIT\n")
	b.WriteString(`put() {
  if [ -e "$2" ] || [ -L "$2" ]; then echo "$1 exists"; return; fi
  if ! (set -C; : > "$2") 2>/dev/null; then
    if [ -e "$2" ] || [ -L "$2" ]; then echo "$1 exists"; else echo "$1 error cannot create file"; fi
    return
  fi
  if cat -- "$t/$1" >> "$2"; then echo "$1 ok"; else rm -f -- "$2"; echo "$1 error write failed"; fi
}
`)
	for i, name := range names {
		b.WriteString("put " + strconv.Itoa(i) + " " + ShellQuote(path.Join(dir, name)) + "\n")
	}
	return b.String()
}

// parsePlaceOutput maps the script output onto per-file results.
func parsePlaceOutput(out string, files []UploadFile) []UploadResult {
	results := make([]UploadResult, len(files))
	for i, f := range files {
		results[i] = UploadResult{Name: f.Name, Size: f.Size, Status: UploadFailed, Error: "no result from remote"}
	}
	for _, line := range strings.Split(out, "\n") {
		idx, rest, _ := strings.Cut(strings.TrimSpace(line), " ")
		i, err := strconv.Atoi(idx)
		if err != nil || i < 0 || i >= len(files) {
			continue
		}
		status, msg, _ := strings.Cut(rest, " ")
		switch status {
		case "ok":
			results[i].Status, results[i].Error = UploadOK, ""
		case "exists":
			results[i].Status, results[i].Error = UploadExists, "a file with this name already exists"
		default:
			results[i].Status, results[i].Error = UploadFailed, msg
		}
	}
	return results
}

// SCPCopier copies files with scp using the same ssh options, identity and
// ControlMaster socket as SSHRunner.
type SCPCopier struct {
	Runner     CommandRunner
	Binary     string // default "scp"
	ControlDir string
}

func (c SCPCopier) Upload(ctx context.Context, site Site, dir string, files []UploadFile) ([]UploadResult, error) {
	if len(files) == 0 {
		return nil, nil
	}
	if !path.IsAbs(dir) || strings.ContainsAny(dir, "\x00\r\n") {
		return nil, fmt.Errorf("invalid remote directory")
	}
	out, err := c.Runner.Run(ctx, site, remoteMkTempCommand(dir))
	if err != nil {
		if strings.Contains(err.Error(), dirMissingMessage) {
			return nil, uploadDirMissingError{err}
		}
		return nil, err
	}
	tmp := strings.TrimSpace(string(out))
	if !remoteTempPattern.MatchString(tmp) {
		return nil, fmt.Errorf("unexpected remote temp dir %q", tmp)
	}
	if err := c.scp(ctx, site, tmp, files); err != nil {
		// Best effort: the place script would have removed it.
		_, _ = c.Runner.Run(context.WithoutCancel(ctx), site, "rm -rf -- "+ShellQuote(tmp))
		return nil, err
	}
	names := make([]string, len(files))
	for i, f := range files {
		names[i] = f.Name
	}
	out, err = c.Runner.Run(ctx, site, remotePlaceScript(tmp, dir, names))
	if err != nil {
		return nil, err
	}
	return parsePlaceOutput(string(out), files), nil
}

// scpArgs builds the scp command line. Local staged files are copied as
// tmp/<index> so no client-supplied name reaches scp.
func scpArgs(site Site, controlDir, tmp string, files []UploadFile) []string {
	args := append([]string{"-q", "-B"}, sshOptions(site, controlDir)...)
	if site.Port != 22 {
		args = append(args, "-P", strconv.Itoa(site.Port))
	}
	args = append(args, "--")
	for _, f := range files {
		args = append(args, f.LocalPath)
	}
	host := site.Host
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return append(args, site.User+"@"+host+":"+tmp+"/")
}

func (c SCPCopier) scp(ctx context.Context, site Site, tmp string, files []UploadFile) error {
	// scp names each remote file after the local base name; the staged files
	// are named 0..n-1, which the place script relies on.
	for i, f := range files {
		if filepath.Base(f.LocalPath) != strconv.Itoa(i) {
			return fmt.Errorf("staged file %d has unexpected name", i)
		}
	}
	bin := c.Binary
	if bin == "" {
		bin = "scp"
	}
	cmd := exec.CommandContext(ctx, bin, scpArgs(site, c.ControlDir, tmp, files)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("scp %s: %s", site.ID, msg)
	}
	return nil
}

// Copier returns the scp copier for this manager, sharing the ssh runner's
// ControlMaster directory when there is one.
func (m *Manager) Copier() Copier {
	c := SCPCopier{Runner: m.Runner}
	if r, ok := m.Runner.(SSHRunner); ok {
		c.ControlDir = r.ControlDir
	}
	return c
}

// LookupAgentPane returns the site and the latest discovered state of an
// agent pane, identified like the browser does (socket id and pane id).
func (m *Manager) LookupAgentPane(siteID, socketRef, paneID string) (Site, Pane, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	state, ok := m.States[siteID]
	if !ok {
		return Site{}, Pane{}, false
	}
	for _, pane := range state.Discovery.Panes {
		if pane.PaneID == paneID && pane.Agent != "" && SocketID(siteID, pane.Socket) == socketRef {
			return state.Site, pane, true
		}
	}
	return Site{}, Pane{}, false
}
