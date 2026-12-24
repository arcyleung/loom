package fleet

import (
	"context"
	"fmt"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const discoveryScript = `set -eu
uid=$(id -u)
sep='|'
printf 'HOST\t%s\n' "$(hostname 2>/dev/null || true)"
for root in "${TMUX_TMPDIR:-/tmp}/tmux-$uid" "/tmp/tmux-$uid"; do find "$root" -maxdepth 2 -type s -print 2>/dev/null | while IFS= read -r sock; do [ -n "$sock" ] || continue; tmux -S "$sock" has-session 2>/dev/null || continue; printf 'SOCKET\t%s\n' "$sock"; tmux -S "$sock" list-panes -a -F "PANE${sep}#{session_id}${sep}#{session_name}${sep}#{window_id}${sep}#{window_name}${sep}#{pane_id}${sep}#{pane_pid}${sep}#{pane_current_command}${sep}#{@loom_color}${sep}#{@loom_tag}" 2>/dev/null || true; tmux -S "$sock" list-panes -a -F "TITLE${sep}#{pane_id}${sep}#{pane_title}" 2>/dev/null || true; tmux -S "$sock" list-panes -a -F "CWD${sep}#{pane_id}${sep}#{pane_current_path}" 2>/dev/null || true; tmux -S "$sock" list-panes -a -F "SRV${sep}#{pane_id}${sep}#{pid}" 2>/dev/null || true; done; done
ps -eo pid=,ppid=,comm= 2>/dev/null | awk '{print "PROC\t"$1"\t"$2"\t"$3}'
`

type CommandRunner interface {
	Run(ctx context.Context, site Site, remoteCommand string) ([]byte, error)
}

type SSHRunner struct {
	Binary string
	// ControlDir enables SSH connection sharing (ControlMaster) with control
	// sockets in this directory, so frequent polls reuse one connection.
	ControlDir string
}

func (r SSHRunner) Run(ctx context.Context, site Site, remoteCommand string) ([]byte, error) {
	bin := r.Binary
	if bin == "" {
		bin = "ssh"
	}
	args := sshOptions(site, r.ControlDir)
	if site.Port != 22 {
		args = append(args, "-p", strconv.Itoa(site.Port))
	}
	args = append(args, site.Address(), remoteCommand)
	out, err := exec.CommandContext(ctx, bin, args...).Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok && len(ee.Stderr) > 0 {
			return nil, fmt.Errorf("ssh %s: %s", site.ID, strings.TrimSpace(string(ee.Stderr)))
		}
		return nil, fmt.Errorf("ssh %s: %w", site.ID, err)
	}
	return out, nil
}

// sshOptions are the ssh options shared by SSHRunner and SCPCopier (scp
// passes -o and -i through to ssh). The port flag differs (-p vs -P), so the
// caller adds it.
func sshOptions(site Site, controlDir string) []string {
	args := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=8", "-o", "ServerAliveInterval=10", "-o", "ServerAliveCountMax=2", "-o", "StrictHostKeyChecking=yes"}
	if controlDir != "" {
		args = append(args, "-o", "ControlMaster=auto", "-o", "ControlPath="+filepath.Join(controlDir, "cm-%C"), "-o", "ControlPersist=60")
	}
	if site.IdentityFile != "" {
		args = append(args, "-i", site.IdentityFile)
	}
	if site.KnownHostsFile != "" {
		args = append(args, "-o", "UserKnownHostsFile="+site.KnownHostsFile)
	}
	return args
}

type Process struct {
	PID  int
	PPID int
	Comm string
}

type Pane struct {
	Socket         string `json:"socket"`
	SessionID      string `json:"session_id"`
	SessionName    string `json:"session_name"`
	WindowID       string `json:"window_id"`
	WindowName     string `json:"window_name"`
	PaneID         string `json:"pane_id"`
	PanePID        int    `json:"pane_pid"`
	CurrentCommand string `json:"current_command"`
	Agent          string `json:"agent,omitempty"`
	Color          string `json:"color,omitempty"`
	Tag            string `json:"tag,omitempty"`
	// CWD is the working directory of the pane's foreground process, without
	// the " (deleted)" suffix Linux adds when that directory is gone.
	CWD string `json:"cwd,omitempty"`
	// CWDDeleted reports that the kernel marked the working directory as
	// deleted: it was removed (and perhaps recreated since) or its filesystem
	// was unmounted, e.g. by a FUSE remount. CWD may then not exist, or may
	// name a different directory than the one the process is in.
	CWDDeleted bool `json:"cwd_deleted,omitempty"`
	// ServerPID is the pid of the tmux server (#{pid}). Pane ids restart from
	// %0 when the server restarts, so (site, socket, ServerPID, PaneID) is the
	// stable pane key.
	ServerPID int `json:"server_pid,omitempty"`
	// Title is the agent-supplied pane title (Claude Code sets it to a short
	// task summary). Empty when it is tmux's default (the hostname) or merely
	// mirrors the Loom tag.
	Title      string    `json:"title,omitempty"`
	ObservedAt time.Time `json:"observed_at"`
}

type Discovery struct {
	Sockets []string `json:"-"`
	Panes   []Pane   `json:"panes"`
}

func Discover(ctx context.Context, runner CommandRunner, site Site) (Discovery, error) {
	b, err := runner.Run(ctx, site, discoveryScript)
	if err != nil {
		return Discovery{}, err
	}
	return ParseDiscovery(string(b))
}

func ParseDiscovery(output string) (Discovery, error) {
	var d Discovery
	seenSockets := map[string]bool{}
	seenPanes := map[string]bool{}
	processes := map[int]Process{}
	currentSocket := ""
	hostname := ""
	titles := map[string]string{}
	cwds := map[string]string{}
	serverPIDs := map[string]int{}
	for _, line := range strings.Split(output, "\n") {
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "PANE|") {
			// The tag is user text and comes last so it may contain the separator.
			fields := strings.SplitN(line, "|", 10)
			if len(fields) == 8 {
				fields = append(fields, "", "")
			}
			if len(fields) != 10 {
				return Discovery{}, fmt.Errorf("invalid pane record with %d fields", len(fields))
			}
			pid, err := strconv.Atoi(fields[6])
			if err != nil {
				return Discovery{}, fmt.Errorf("invalid pane pid %q: %w", fields[6], err)
			}
			paneKey := currentSocket + "\x00" + fields[1] + "\x00" + fields[3] + "\x00" + fields[5]
			if seenPanes[paneKey] {
				continue
			}
			seenPanes[paneKey] = true
			d.Panes = append(d.Panes, Pane{Socket: currentSocket, SessionID: fields[1], SessionName: fields[2], WindowID: fields[3], WindowName: fields[4], PaneID: fields[5], PanePID: pid, CurrentCommand: fields[7], Agent: recognizedAgent(fields[7]), Color: validColorOrEmpty(fields[8]), Tag: fields[9], ObservedAt: time.Now().UTC()})
			continue
		}
		// TITLE and CWD records keep their free-text value last so it may
		// contain the separator; they are separate records for that reason.
		if rest, ok := strings.CutPrefix(line, "TITLE|"); ok {
			if id, v, ok := strings.Cut(rest, "|"); ok {
				titles[currentSocket+"\x00"+id] = v
			}
			continue
		}
		if rest, ok := strings.CutPrefix(line, "CWD|"); ok {
			if id, v, ok := strings.Cut(rest, "|"); ok {
				cwds[currentSocket+"\x00"+id] = v
			}
			continue
		}
		if rest, ok := strings.CutPrefix(line, "SRV|"); ok {
			if id, v, ok := strings.Cut(rest, "|"); ok {
				if pid, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
					serverPIDs[currentSocket+"\x00"+id] = pid
				}
			}
			continue
		}
		fields := strings.Split(line, "\t")
		switch fields[0] {
		case "HOST":
			if len(fields) == 2 {
				hostname = strings.TrimSpace(fields[1])
			}
		case "SOCKET":
			if len(fields) != 2 || fields[1] == "" {
				return Discovery{}, fmt.Errorf("invalid socket record")
			}
			if !seenSockets[fields[1]] {
				seenSockets[fields[1]] = true
				d.Sockets = append(d.Sockets, fields[1])
			}
			currentSocket = fields[1]
		case "PROC":
			if len(fields) != 4 {
				continue
			}
			pid, e1 := strconv.Atoi(strings.TrimSpace(fields[1]))
			ppid, e2 := strconv.Atoi(strings.TrimSpace(fields[2]))
			if e1 == nil && e2 == nil {
				processes[pid] = Process{PID: pid, PPID: ppid, Comm: fields[3]}
			}
		}
	}
	for i := range d.Panes {
		key := d.Panes[i].Socket + "\x00" + d.Panes[i].PaneID
		d.Panes[i].CWD, d.Panes[i].CWDDeleted = NormalizeCWD(cwds[key])
		d.Panes[i].ServerPID = serverPIDs[key]
		d.Panes[i].Title = cleanPaneTitle(titles[key], hostname, d.Panes[i].Tag, d.Panes[i].CWD)
	}
	for i := range d.Panes {
		seen := map[int]bool{}
		pid := d.Panes[i].PanePID
		for steps := 0; pid > 1 && steps < 64 && !seen[pid]; steps++ {
			seen[pid] = true
			p, ok := processes[pid]
			if !ok {
				break
			}
			switch p.Comm {
			case "claude", "codex", "opencode", "codeagentcli":
				d.Panes[i].Agent = p.Comm
			}
			pid = p.PPID
		}
	}
	return d, nil
}

// deletedSuffix is what Linux appends to a /proc/PID/cwd link (and so to
// tmux's #{pane_current_path}) whose directory no longer exists.
const deletedSuffix = " (deleted)"

// NormalizeCWD strips the " (deleted)" suffix from a working directory read
// from /proc and reports whether it was there.
func NormalizeCWD(cwd string) (string, bool) {
	if p, ok := strings.CutSuffix(cwd, deletedSuffix); ok && strings.HasPrefix(p, "/") {
		return p, true
	}
	return cwd, false
}

func recognizedAgent(command string) string {
	command = strings.TrimSpace(command)
	switch command {
	case "claude", "codex", "opencode", "codeagentcli":
		return command
	default:
		return ""
	}
}

// cleanPaneTitle strips the status glyphs agents prefix to their titles
// (Claude Code uses a spinner or "✳") and drops titles that carry no
// information: tmux's default (the hostname), a copy of the Loom tag, and the
// working directory's base name (Codex's default title).
func cleanPaneTitle(title, hostname, tag, cwd string) string {
	title = strings.TrimSpace(title)
	title = strings.TrimLeftFunc(title, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	title = strings.TrimSpace(title)
	if title == "" || (hostname != "" && title == hostname) || (tag != "" && title == strings.TrimSpace(tag)) || (cwd != "" && title == path.Base(cwd)) {
		return ""
	}
	return title
}

func PaneKeyOf(siteID string, p Pane) string {
	return siteID + "|" + p.Socket + "|" + strconv.Itoa(p.ServerPID) + "|" + p.PaneID
}
