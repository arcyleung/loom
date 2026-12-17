package loom

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// The Notes tab is a Mind Elixir mind map (https://github.com/SSShooter/mind-elixir-core).
// Maps are handled as generic JSON objects so fields this package does not know
// about (arrows, summaries, icons, theme, ...) survive a round trip unchanged.
//
// Live nodes for sites and agent sessions carry metadata.loom and stable IDs.
// mergeNotes refreshes their live fields from discovery while keeping every
// user-added child, so notes attached to a session stay with that session.

const (
	notesRootID   = "loom-root"
	liveKindSite  = "site"
	liveKindAgent = "session"
	maxNoteLength = 2000
)

type notesCodexResult struct {
	Reply      string           `json:"reply"`
	Operations []notesOperation `json:"operations"`
}

type notesOperation struct {
	Op       string `json:"op"`
	ParentID string `json:"parent_id,omitempty"`
	Text     string `json:"text,omitempty"`
}

func siteNodeID(siteID string) string { return "site-" + siteID }

func sessionNodeID(siteID, socket, session string) string {
	h := sha256.Sum256([]byte(siteID + "\x00" + socket + "\x00" + session))
	return "agent-" + hex.EncodeToString(h[:])[:16]
}

func newNoteID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "note-" + hex.EncodeToString(b)
}

// liveNode is a site or agent session derived from discovery.
type liveNode struct {
	id, parentID string
	fields       map[string]any
}

func liveNotesNodes(states []SiteState) []liveNode {
	var nodes []liveNode
	for _, state := range states {
		siteID := siteNodeID(state.Site.ID)
		nodes = append(nodes, liveNode{id: siteID, parentID: notesRootID, fields: map[string]any{
			"topic":    state.Site.Name,
			"tags":     []any{map[string]any{"text": state.Status, "style": statusTagStyle(state.Status)}},
			"metadata": map[string]any{"loom": liveKindSite, "live": true, "site_id": state.Site.ID, "host": state.Site.Address(), "port": state.Site.Port},
		}})
		// Group agent panes by session, keeping discovery order.
		var order []string
		sessions := map[string][]Pane{}
		for _, pane := range state.Discovery.Panes {
			if pane.Agent == "" {
				continue
			}
			id := sessionNodeID(state.Site.ID, pane.Socket, pane.SessionName)
			if sessions[id] == nil {
				order = append(order, id)
			}
			sessions[id] = append(sessions[id], pane)
		}
		for _, id := range order {
			panes := sessions[id]
			first := panes[0]
			lines := []string{first.SessionName + " · " + first.Agent}
			seenLine := map[string]bool{}
			var metaPanes []any
			for _, p := range panes {
				line := p.CWD
				if len(panes) > 1 {
					line = p.Agent + " " + p.CWD
				}
				if p.CWD != "" && !seenLine[line] {
					seenLine[line] = true
					lines = append(lines, line)
				}
				metaPanes = append(metaPanes, map[string]any{"pane_id": p.PaneID, "agent": p.Agent, "cwd": p.CWD, "title": p.Title, "tag": p.Tag})
			}
			fields := map[string]any{
				"topic": strings.Join(lines, "\n"),
				"metadata": map[string]any{
					"loom": liveKindAgent, "live": true,
					"site_id": state.Site.ID, "host": state.Site.Address(), "port": state.Site.Port,
					"session": first.SessionName, "panes": metaPanes,
				},
			}
			pane := first
			var tags []any
			if pane.Tag != "" {
				tag := map[string]any{"text": pane.Tag}
				if pane.Color != "" {
					tag["style"] = map[string]any{"background": pane.Color, "color": contrastText(pane.Color)}
				}
				tags = append(tags, tag)
			}
			fields["tags"] = tags
			if pane.Color != "" {
				fields["style"] = map[string]any{"border": "2px solid " + pane.Color}
			} else {
				fields["style"] = nil
			}
			nodes = append(nodes, liveNode{id: id, parentID: siteID, fields: fields})
		}
	}
	return nodes
}

func statusTagStyle(status string) map[string]any {
	if status == "healthy" {
		return map[string]any{"background": "#14532d", "color": "#bbf7d0"}
	}
	return map[string]any{"background": "#7f1d1d", "color": "#fecaca"}
}

func contrastText(hex string) string {
	var r, g, b int
	if _, err := fmt.Sscanf(hex, "#%02x%02x%02x", &r, &g, &b); err != nil {
		return "#ffffff"
	}
	if (r*299+g*587+b*114)/1000 > 150 {
		return "#111111"
	}
	return "#ffffff"
}

func newNotesMap() map[string]any {
	return map[string]any{
		"nodeData":  map[string]any{"id": notesRootID, "topic": "Loom", "children": []any{}},
		"direction": 2, // MindElixir.SIDE
	}
}

// notesNodeIndex maps node IDs to nodes and their parents.
type notesNodeIndex struct {
	nodes   map[string]map[string]any
	parents map[string]map[string]any
}

func indexNotes(root map[string]any) notesNodeIndex {
	idx := notesNodeIndex{nodes: map[string]map[string]any{}, parents: map[string]map[string]any{}}
	var walk func(n, parent map[string]any, depth int)
	walk = func(n, parent map[string]any, depth int) {
		id, _ := n["id"].(string)
		if id == "" || depth > 64 || idx.nodes[id] != nil {
			return
		}
		idx.nodes[id] = n
		idx.parents[id] = parent
		for _, c := range children(n) {
			if child, ok := c.(map[string]any); ok {
				walk(child, n, depth+1)
			}
		}
	}
	walk(root, nil, 0)
	return idx
}

func children(n map[string]any) []any {
	c, _ := n["children"].([]any)
	return c
}

func appendChild(parent, child map[string]any) {
	parent["children"] = append(children(parent), child)
}

// mergeNotes returns saved (or a fresh map) with live site and session nodes
// refreshed from states. Live nodes keep their position and user children;
// new ones are appended under their site; vanished ones are marked offline.
func mergeNotes(saved map[string]any, states []SiteState) map[string]any {
	data := saved
	root, _ := data["nodeData"].(map[string]any)
	if root == nil || root["id"] == nil {
		data = newNotesMap()
		root = data["nodeData"].(map[string]any)
	}
	idx := indexNotes(root)
	live := map[string]bool{}
	for _, ln := range liveNotesNodes(states) {
		live[ln.id] = true
		node := idx.nodes[ln.id]
		if node == nil {
			node = map[string]any{"id": ln.id, "children": []any{}}
			parent := idx.nodes[ln.parentID]
			if parent == nil {
				parent = root
			}
			appendChild(parent, node)
			idx.nodes[ln.id] = node
			idx.parents[ln.id] = parent
		}
		for k, v := range ln.fields {
			if v == nil {
				delete(node, k)
			} else {
				node[k] = v
			}
		}
	}
	for id, node := range idx.nodes {
		meta, _ := node["metadata"].(map[string]any)
		if meta == nil || meta["loom"] == nil || live[id] {
			continue
		}
		meta["live"] = false
		node["tags"] = []any{map[string]any{"text": "offline", "style": map[string]any{"background": "#374151", "color": "#d1d5db"}}}
		node["style"] = map[string]any{"color": "#94a3b8"}
	}
	return data
}

// applyNotesOperations applies assistant edits. Unknown parents fall back to
// the root so a note is never silently dropped.
func applyNotesOperations(data map[string]any, operations []notesOperation) (map[string]any, int) {
	root, _ := data["nodeData"].(map[string]any)
	if root == nil {
		data = newNotesMap()
		root = data["nodeData"].(map[string]any)
	}
	idx := indexNotes(root)
	applied := 0
	for _, op := range operations {
		text := strings.TrimSpace(op.Text)
		if op.Op != "add_note" || text == "" {
			continue
		}
		if r := []rune(text); len(r) > maxNoteLength {
			text = string(r[:maxNoteLength])
		}
		parent := idx.nodes[op.ParentID]
		if parent == nil {
			parent = root
		}
		node := map[string]any{"id": newNoteID(), "topic": text}
		appendChild(parent, node)
		idx.nodes[node["id"].(string)] = node
		if parent["expanded"] == false {
			parent["expanded"] = true
		}
		applied++
	}
	return data, applied
}

// notesOutline renders the map as an indented "id: topic" outline for the
// assistant prompt, so it can choose a parent_id.
func notesOutline(data map[string]any) string {
	root, _ := data["nodeData"].(map[string]any)
	if root == nil {
		return ""
	}
	var b strings.Builder
	var walk func(n map[string]any, depth int)
	walk = func(n map[string]any, depth int) {
		if depth > 64 || b.Len() > 32<<10 {
			return
		}
		topic, _ := n["topic"].(string)
		fmt.Fprintf(&b, "%s- [%v] %s\n", strings.Repeat("  ", depth), n["id"], strings.ReplaceAll(topic, "\n", " / "))
		for _, c := range children(n) {
			if child, ok := c.(map[string]any); ok {
				walk(child, depth+1)
			}
		}
	}
	walk(root, 0)
	return b.String()
}

func runCodexNotes(ctx context.Context, message string, data map[string]any) (string, map[string]any, string, error) {
	codex, err := exec.LookPath("codex")
	if err != nil {
		return "", nil, "", err
	}
	schemaFile, err := os.CreateTemp("", "loom-notes-schema-*.json")
	if err != nil {
		return "", nil, "", err
	}
	schemaPath := schemaFile.Name()
	defer os.Remove(schemaPath)
	outputFile, err := os.CreateTemp("", "loom-notes-output-*.json")
	if err != nil {
		return "", nil, "", err
	}
	outputPath := outputFile.Name()
	_ = outputFile.Close()
	defer os.Remove(outputPath)
	schema := `{"type":"object","additionalProperties":false,"properties":{"reply":{"type":"string"},"operations":{"type":"array","items":{"type":"object","additionalProperties":false,"properties":{"op":{"type":"string","enum":["add_note"]},"parent_id":{"type":"string"},"text":{"type":"string"}},"required":["op","parent_id","text"]}}},"required":["reply","operations"]}`
	if _, err := schemaFile.WriteString(schema); err != nil {
		_ = schemaFile.Close()
		return "", nil, "", err
	}
	if err := schemaFile.Close(); err != nil {
		return "", nil, "", err
	}
	prompt := fmt.Sprintf(`You are the Loom Notes assistant. Respond only with JSON matching the supplied schema. The notes are a mind map; each line of the outline below is "[node id] topic". The only supported operation is add_note: it adds a child note with the given text under parent_id (use an id from the outline; use %q for the top level). Notes may be multi-line. If no supported edit is requested, return an empty operations list. Do not modify files or run commands. Keep reply concise.

User request:
%s

Current mind map outline:

%s`, notesRootID, message, notesOutline(data))
	cmd := exec.CommandContext(ctx, codex, "exec", "--ephemeral", "--sandbox", "read-only", "--skip-git-repo-check", "--model", "gpt-6-sol", "-c", "model_reasoning_effort=\"low\"", "--output-schema", schemaPath, "--output-last-message", outputPath, prompt)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", nil, "", fmt.Errorf("codex notes: %w: %s", err, strings.TrimSpace(string(out)))
	}
	b, err := os.ReadFile(outputPath)
	if err != nil {
		return "", nil, "", err
	}
	var result notesCodexResult
	if err := json.Unmarshal(b, &result); err != nil {
		return "", nil, "", fmt.Errorf("codex returned invalid notes JSON")
	}
	if strings.TrimSpace(result.Reply) == "" {
		result.Reply = "Updated the notes."
	}
	updated, _ := applyNotesOperations(data, result.Operations)
	return result.Reply, updated, "codex", nil
}

func fallbackNotes(message string, data map[string]any) (string, map[string]any) {
	lower := strings.ToLower(strings.TrimSpace(message))
	if strings.HasPrefix(lower, "refresh") || strings.Contains(lower, "show connected") {
		return "Refreshed the notes from the current Loom tree. Codex was unavailable, so this was applied locally.", data
	}
	if index := strings.Index(lower, "add note:"); index >= 0 {
		if note := strings.TrimSpace(message[index+len("add note:"):]); note != "" {
			updated, _ := applyNotesOperations(data, []notesOperation{{Op: "add_note", Text: note}})
			return "Added your note at the top level because Codex was unavailable.", updated
		}
	}
	return "I could not reach the local Codex CLI, so I kept the notes unchanged. Try ‘refresh’ or ‘add note: …’ once Codex is available.", data
}
