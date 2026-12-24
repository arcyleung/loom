package trajectory

import (
	"net/url"
	"path"
	"regexp"
	"strings"
)

// Effect kinds recorded from agent tool calls.
const (
	EffectFileWrite = "file_write"
	EffectFileEdit  = "file_edit"
	EffectExec      = "exec"
	EffectGitCommit = "git_commit"
	EffectGitPush   = "git_push"
	EffectFetch     = "fetch"
)

// Step kinds decide which effects a tool call has.
const (
	stepExec  = "exec"
	stepWrite = "write"
	stepEdit  = "edit"
	stepPatch = "patch"
	stepFetch = "fetch"
	stepOther = "other"
)

var (
	// git [global options] commit / push, at the start of a shell command
	// (after ;, &&, ||, |, (, or a newline).
	gitCommitCmd = regexp.MustCompile(`(?:^|[;&|(\n]|\bthen\b|\bdo\b)\s*(?:[A-Za-z_][A-Za-z0-9_]*=\S*\s+)*git(?:\s+(?:-C|-c|--git-dir|--work-tree)(?:\s+|=)\S+|\s+--?[a-z][a-z-]*)*\s+commit\b`)
	gitPushCmd   = regexp.MustCompile(`(?:^|[;&|(\n]|\bthen\b|\bdo\b)\s*(?:[A-Za-z_][A-Za-z0-9_]*=\S*\s+)*git(?:\s+(?:-C|-c|--git-dir|--work-tree)(?:\s+|=)\S+|\s+--?[a-z][a-z-]*)*\s+push\b([^;&|\n]*)`)
	gitDirArg    = regexp.MustCompile(`\bgit\s+-C\s+("[^"]+"|'[^']+'|\S+)`)
	// "[main 1a2b3c4] message" / "[main (root-commit) 1a2b3c4] message".
	commitSHA = regexp.MustCompile(`\[[^\]\n]*?\s([0-9a-f]{7,40})\]`)
	// apply_patch file headers, in raw patch text or inside a JSON/JS string.
	patchFile = regexp.MustCompile(`\*\*\* (Add|Update|Delete) File: ([^\n\\"]+)|\*\*\* Move to: ([^\n\\"]+)`)
)

// effectSpec is an effect before it is stored.
type effectSpec struct {
	Kind   string
	Target string
	Detail map[string]any
	Commit string
}

// patchPaths lists the files an apply_patch body touches.
func patchPaths(patch string) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range patchFile.FindAllStringSubmatch(patch, -1) {
		p := strings.TrimSpace(m[2])
		if p == "" {
			p = strings.TrimSpace(m[3])
		}
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

// execEffects classifies one shell command. output is only read to find a
// commit SHA; it is never stored.
func execEffects(command string, exit *int, ok bool, output string) []effectSpec {
	detail := map[string]any{}
	if exit != nil {
		detail["exit_code"] = *exit
	}
	out := []effectSpec{{Kind: EffectExec, Target: command, Detail: detail}}
	succeeded := ok && (exit == nil || *exit == 0)
	if !succeeded {
		return out
	}
	for _, p := range shellWrites(command) {
		out = append(out, effectSpec{Kind: EffectFileWrite, Target: p, Detail: map[string]any{"via": "shell"}})
	}
	repo := ""
	if m := gitDirArg.FindStringSubmatch(command); m != nil {
		repo = strings.Trim(m[1], `"'`)
	}
	if gitCommitCmd.MatchString(command) {
		e := effectSpec{Kind: EffectGitCommit, Detail: map[string]any{}}
		if m := commitSHA.FindStringSubmatch(output); m != nil {
			e.Commit, e.Target = m[1], m[1]
			e.Detail["sha"] = m[1]
		}
		if repo != "" {
			e.Detail["repo"] = repo
			if e.Target == "" {
				e.Target = repo
			}
		}
		out = append(out, e)
	}
	if m := gitPushCmd.FindStringSubmatch(command); m != nil {
		e := effectSpec{Kind: EffectGitPush, Target: strings.TrimSpace(m[1]), Detail: map[string]any{}}
		if repo != "" {
			e.Detail["repo"] = repo
		}
		out = append(out, e)
	}
	return out
}

// stepEffects derives the effects of a finished step.
func stepEffects(p *pendingStep, ok bool, exit *int, output string) []effectSpec {
	var out []effectSpec
	switch p.Kind {
	case stepExec:
		for _, c := range p.Commands {
			out = append(out, execEffects(c, exit, ok, output)...)
		}
		if ok {
			for _, path := range p.Paths {
				out = append(out, effectSpec{Kind: EffectFileEdit, Target: path})
			}
		}
	case stepWrite:
		if ok && p.Target != "" {
			out = append(out, effectSpec{Kind: EffectFileWrite, Target: p.Target})
		}
	case stepEdit:
		if ok && p.Target != "" {
			out = append(out, effectSpec{Kind: EffectFileEdit, Target: p.Target})
		}
	case stepPatch:
		if ok {
			for _, path := range p.Paths {
				out = append(out, effectSpec{Kind: EffectFileEdit, Target: path})
			}
		}
	case stepFetch:
		if ok && p.Target != "" {
			out = append(out, effectSpec{Kind: EffectFetch, Target: p.Target})
		}
	}
	return out
}

// effectBasename is the indexed short name of an effect target: the file
// name of a path, the host of a URL.
func effectBasename(kind, target string) string {
	switch kind {
	case EffectFileWrite, EffectFileEdit:
		return path.Base(target)
	case EffectFetch:
		if u, err := url.Parse(target); err == nil && u.Host != "" {
			return u.Host
		}
	}
	return ""
}
