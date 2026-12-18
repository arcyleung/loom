package trajectory

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Probes are fixed, parameterized, read-only checks the head runs on a site
// over a separate SSH exec (see probes.go). This file only defines and
// validates them; nobody can supply raw shell. A probe is a JSON object with
// exactly one key, the probe kind:
//
//	{"file_exists": "/srv/app/serve.sh"}             path ($cwd/... and relative paths allowed)
//	{"file_sha256": ["serve.sh", "<64 hex>"]}         or just a path to report the hash
//	{"port_listening": {"port": 8010, "addr": "127.0.0.1"}}   addr optional
//	{"process_running": "uvicorn .*:8010"}            pgrep -f extended regex
//	{"git_head": ["$cwd", "<7-40 hex>"]}              or just a repo to report HEAD
//	{"git_clean": "$cwd"}
//	{"http_ok": "http://127.0.0.1:8010/health"}       loopback URLs only

// Probe kinds.
const (
	ProbeFileExists     = "file_exists"
	ProbeFileSHA256     = "file_sha256"
	ProbePortListening  = "port_listening"
	ProbeProcessRunning = "process_running"
	ProbeGitHead        = "git_head"
	ProbeGitClean       = "git_clean"
	ProbeHTTPOK         = "http_ok"
)

var probeKinds = []string{ProbeFileExists, ProbeFileSHA256, ProbePortListening, ProbeProcessRunning, ProbeGitHead, ProbeGitClean, ProbeHTTPOK}

const (
	maxProbePath    = 1024
	maxProbePattern = 200
	maxProbeURL     = 2048
)

// ProbeSpec is one validated probe.
type ProbeSpec struct {
	Kind    string
	Path    string // file_exists, file_sha256; git_head, git_clean (the repo)
	SHA     string // file_sha256, git_head; empty reports the value only
	Port    int    // port_listening
	Addr    string // port_listening; empty means any address
	Pattern string // process_running
	URL     string // http_ok
}

var hexRe = regexp.MustCompile(`^[0-9a-f]+$`)

func HasControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return true
		}
	}
	return false
}

// validProbePath accepts absolute paths, paths relative to the agent's cwd,
// and paths starting with $cwd. They are resolved and shell-quoted when the
// probe runs.
func validProbePath(what, p string) error {
	switch {
	case p == "":
		return fmt.Errorf("%s is required", what)
	case len(p) > maxProbePath:
		return fmt.Errorf("%s is longer than %d bytes", what, maxProbePath)
	case !utf8.ValidString(p) || HasControl(p):
		return fmt.Errorf("%s must not contain control characters", what)
	case strings.HasPrefix(p, "~"):
		return fmt.Errorf("%s: ~ is not expanded; use an absolute path or $cwd", what)
	case strings.HasPrefix(p, "$") && p != "$cwd" && !strings.HasPrefix(p, "$cwd/"):
		return fmt.Errorf("%s: only $cwd may be used as a variable", what)
	}
	return nil
}

func validSHA(what, s string, minLen, maxLen int) (string, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if len(s) < minLen || len(s) > maxLen || !hexRe.MatchString(s) {
		if minLen == maxLen {
			return "", fmt.Errorf("%s must be %d hex characters", what, minLen)
		}
		return "", fmt.Errorf("%s must be %d-%d hex characters", what, minLen, maxLen)
	}
	return s, nil
}

// pathAndSHA decodes "p" or ["p"] or ["p", "sha"].
func pathAndSHA(raw json.RawMessage) (string, string, error) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, "", nil
	}
	var arr []string
	if err := json.Unmarshal(raw, &arr); err != nil || len(arr) < 1 || len(arr) > 2 {
		return "", "", fmt.Errorf("expected a path string or [path, sha]")
	}
	if len(arr) == 1 {
		return arr[0], "", nil
	}
	return arr[0], arr[1], nil
}

// validLoopbackURL accepts http(s) URLs whose host is 127.0.0.1, localhost or
// [::1], without credentials.
func validLoopbackURL(raw string) error {
	if raw == "" || len(raw) > maxProbeURL || HasControl(raw) || strings.ContainsAny(raw, " \\") || !utf8.ValidString(raw) {
		return fmt.Errorf("http_ok: invalid URL")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("http_ok: invalid URL: %v", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("http_ok: only http and https URLs are allowed")
	}
	if u.Opaque != "" || u.User != nil {
		return fmt.Errorf("http_ok: URLs with credentials are not allowed")
	}
	switch u.Host {
	case "127.0.0.1", "localhost", "[::1]":
	default:
		host, port, err := net.SplitHostPort(u.Host)
		if err != nil || (host != "127.0.0.1" && host != "localhost" && host != "::1") {
			return fmt.Errorf("http_ok: only loopback URLs (127.0.0.1, localhost, [::1]) are allowed")
		}
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
			return fmt.Errorf("http_ok: invalid port %q", port)
		}
	}
	return nil
}

// ParseProbe validates a probe object such as {"file_exists": "/x"}.
func ParseProbe(raw json.RawMessage) (ProbeSpec, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || len(obj) != 1 {
		return ProbeSpec{}, fmt.Errorf("a probe is an object with exactly one key, one of %s", strings.Join(probeKinds, ", "))
	}
	var kind string
	var arg json.RawMessage
	for k, v := range obj {
		kind, arg = k, v
	}
	p := ProbeSpec{Kind: kind}
	str := func() (string, error) {
		var s string
		if err := json.Unmarshal(arg, &s); err != nil {
			return "", fmt.Errorf("%s expects a string", kind)
		}
		return s, nil
	}
	var err error
	switch kind {
	case ProbeFileExists:
		if p.Path, err = str(); err == nil {
			err = validProbePath("file_exists path", p.Path)
		}
	case ProbeFileSHA256:
		var sha string
		if p.Path, sha, err = pathAndSHA(arg); err != nil {
			return p, fmt.Errorf("file_sha256: %w", err)
		}
		if err = validProbePath("file_sha256 path", p.Path); err == nil && sha != "" {
			p.SHA, err = validSHA("file_sha256 sha", sha, 64, 64)
		}
	case ProbeGitHead:
		var sha string
		if p.Path, sha, err = pathAndSHA(arg); err != nil {
			return p, fmt.Errorf("git_head: %w", err)
		}
		if err = validProbePath("git_head repo", p.Path); err == nil && sha != "" {
			p.SHA, err = validSHA("git_head sha", sha, 7, 40)
		}
	case ProbeGitClean:
		if p.Path, err = str(); err == nil {
			err = validProbePath("git_clean repo", p.Path)
		}
	case ProbePortListening:
		var a struct {
			Port json.Number `json:"port"`
			Addr string      `json:"addr"`
		}
		dec := json.NewDecoder(bytes.NewReader(arg))
		dec.DisallowUnknownFields()
		dec.UseNumber()
		if err := dec.Decode(&a); err != nil {
			return p, fmt.Errorf(`port_listening expects {"port": N, "addr": "ip"}`)
		}
		n, perr := strconv.Atoi(a.Port.String())
		if perr != nil || n < 1 || n > 65535 {
			return p, fmt.Errorf("port_listening: port must be 1-65535")
		}
		p.Port = n
		switch addr := strings.TrimSpace(a.Addr); addr {
		case "", "*":
		default:
			addr = strings.Trim(addr, "[]")
			ip := net.ParseIP(addr)
			if ip == nil {
				return p, fmt.Errorf("port_listening: addr must be an IP address")
			}
			p.Addr = ip.String()
		}
	case ProbeProcessRunning:
		if p.Pattern, err = str(); err != nil {
			break
		}
		switch {
		case strings.TrimSpace(p.Pattern) == "":
			err = fmt.Errorf("process_running: pattern is required")
		case len(p.Pattern) > maxProbePattern:
			err = fmt.Errorf("process_running: pattern is longer than %d bytes", maxProbePattern)
		case HasControl(p.Pattern) || !utf8.ValidString(p.Pattern):
			err = fmt.Errorf("process_running: pattern must not contain control characters")
		default:
			if _, cerr := regexp.CompilePOSIX(p.Pattern); cerr != nil {
				err = fmt.Errorf("process_running: invalid extended regex: %v", cerr)
			}
		}
	case ProbeHTTPOK:
		if p.URL, err = str(); err == nil {
			err = validLoopbackURL(p.URL)
		}
	default:
		return p, fmt.Errorf("unknown probe %q; allowed: %s", kind, strings.Join(probeKinds, ", "))
	}
	return p, err
}

// MarshalJSON writes the canonical form of the probe.
func (p ProbeSpec) MarshalJSON() ([]byte, error) {
	var arg any
	switch p.Kind {
	case ProbeFileExists, ProbeGitClean:
		arg = p.Path
	case ProbeFileSHA256, ProbeGitHead:
		if p.SHA == "" {
			arg = p.Path
		} else {
			arg = []string{p.Path, p.SHA}
		}
	case ProbePortListening:
		m := map[string]any{"port": p.Port}
		if p.Addr != "" {
			m["addr"] = p.Addr
		}
		arg = m
	case ProbeProcessRunning:
		arg = p.Pattern
	case ProbeHTTPOK:
		arg = p.URL
	default:
		return nil, fmt.Errorf("unknown probe %q", p.Kind)
	}
	return json.Marshal(map[string]any{p.Kind: arg})
}

// usesCWD reports whether the probe needs the agent's cwd to resolve a path.
func (p ProbeSpec) usesCWD() bool {
	return p.Path != "" && !path.IsAbs(p.Path)
}

// resolveProbePath expands $cwd and relative paths against cwd and cleans
// the result, which is always absolute.
func resolveProbePath(p, cwd string) (string, error) {
	if rest, ok := strings.CutPrefix(p, "$cwd"); ok {
		p = "./" + rest
	}
	if !path.IsAbs(p) {
		if cwd == "" || !path.IsAbs(cwd) {
			return "", fmt.Errorf("path %q is relative but the agent's cwd is unknown", p)
		}
		p = path.Join(cwd, p)
	}
	return path.Clean(p), nil
}
