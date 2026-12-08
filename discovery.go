package loom

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const discoveryScript = `set -eu
uid=$(id -u)
sep='|'
for root in "${TMUX_TMPDIR:-/tmp}/tmux-$uid" "/tmp/tmux-$uid"; do find "$root" -maxdepth 2 -type s -print 2>/dev/null | while IFS= read -r sock; do [ -n "$sock" ] || continue; tmux -S "$sock" has-session 2>/dev/null || continue; printf 'SOCKET\t%s\n' "$sock"; tmux -S "$sock" list-panes -a -F "PANE${sep}#{session_id}${sep}#{session_name}${sep}#{window_id}${sep}#{window_name}${sep}#{pane_id}${sep}#{pane_pid}${sep}#{pane_current_command}${sep}#{@loom_color}${sep}#{@loom_tag}" 2>/dev/null || true; done; done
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
	args := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=8", "-o", "ServerAliveInterval=10", "-o", "ServerAliveCountMax=2", "-o", "StrictHostKeyChecking=yes"}
	if r.ControlDir != "" {
		args = append(args, "-o", "ControlMaster=auto", "-o", "ControlPath="+filepath.Join(r.ControlDir, "cm-%C"), "-o", "ControlPersist=60")
	}
	if site.Port != 22 {
		args = append(args, "-p", strconv.Itoa(site.Port))
	}
	if site.IdentityFile != "" {
		args = append(args, "-i", site.IdentityFile)
	}
	if site.KnownHostsFile != "" {
		args = append(args, "-o", "UserKnownHostsFile="+site.KnownHostsFile)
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

type Process struct {
	PID  int
	PPID int
	Comm string
}

type Pane struct {
	Socket         string    `json:"socket"`
	SessionID      string    `json:"session_id"`
	SessionName    string    `json:"session_name"`
	WindowID       string    `json:"window_id"`
	WindowName     string    `json:"window_name"`
	PaneID         string    `json:"pane_id"`
	PanePID        int       `json:"pane_pid"`
	CurrentCommand string    `json:"current_command"`
	Agent          string    `json:"agent,omitempty"`
	Color          string    `json:"color,omitempty"`
	Tag            string    `json:"tag,omitempty"`
	ObservedAt     time.Time `json:"observed_at"`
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
	return parseDiscovery(string(b))
}

func parseDiscovery(output string) (Discovery, error) {
	var d Discovery
	seenSockets := map[string]bool{}
	seenPanes := map[string]bool{}
	processes := map[int]Process{}
	currentSocket := ""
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
		fields := strings.Split(line, "\t")
		switch fields[0] {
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

func recognizedAgent(command string) string {
	command = strings.TrimSpace(command)
	switch command {
	case "claude", "codex", "opencode", "codeagentcli":
		return command
	default:
		return ""
	}
}
