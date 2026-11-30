package loom

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"os"
	"os/exec"
	"strings"
	"time"
)

type notesCodexResult struct {
	Reply      string           `json:"reply"`
	Operations []notesOperation `json:"operations"`
}

type notesOperation struct {
	Op   string `json:"op"`
	Text string `json:"text,omitempty"`
}

func runCodexNotes(ctx context.Context, message, xml string, states []SiteState) (string, string, string, error) {
	codex, err := exec.LookPath("codex")
	if err != nil {
		return "", "", "", err
	}
	schemaFile, err := os.CreateTemp("", "loom-notes-schema-*.json")
	if err != nil {
		return "", "", "", err
	}
	schemaPath := schemaFile.Name()
	defer os.Remove(schemaPath)
	outputFile, err := os.CreateTemp("", "loom-notes-output-*.json")
	if err != nil {
		return "", "", "", err
	}
	outputPath := outputFile.Name()
	_ = outputFile.Close()
	defer os.Remove(outputPath)
	schema := `{"type":"object","additionalProperties":false,"properties":{"reply":{"type":"string"},"operations":{"type":"array","items":{"type":"object","additionalProperties":false,"properties":{"op":{"type":"string","enum":["add_note"]},"text":{"type":"string"}},"required":["op","text"]}}},"required":["reply","operations"]}`
	if _, err := schemaFile.WriteString(schema); err != nil {
		_ = schemaFile.Close()
		return "", "", "", err
	}
	if err := schemaFile.Close(); err != nil {
		return "", "", "", err
	}
	prompt := fmt.Sprintf(`You are the Loom Notes assistant. Respond only with JSON matching the supplied schema. Make compact diagram operations for the user's request. The only supported operation is add_note with a short text. If no supported edit is requested, return an empty operations list. Do not modify files or run commands. Keep reply concise.

User request:
%s

Current connected tree:

%s`, message, notesTreeText(states))
	cmd := exec.CommandContext(ctx, codex, "exec", "--ephemeral", "--sandbox", "read-only", "--skip-git-repo-check", "--model", "gpt-6-sol", "-c", "model_reasoning_effort=\"low\"", "--output-schema", schemaPath, "--output-last-message", outputPath, prompt)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", "", "", fmt.Errorf("codex notes: %w: %s", err, strings.TrimSpace(string(out)))
	}
	b, err := os.ReadFile(outputPath)
	if err != nil {
		return "", "", "", err
	}
	var result notesCodexResult
	if err := json.Unmarshal(b, &result); err != nil {
		return "", "", "", fmt.Errorf("codex returned invalid notes JSON")
	}
	if strings.TrimSpace(result.Reply) == "" {
		result.Reply = "Updated the diagram."
	}
	return result.Reply, applyNotesOperations(xml, result.Operations), "codex", nil
}

func applyNotesOperations(xml string, operations []notesOperation) string {
	for _, operation := range operations {
		if operation.Op != "add_note" || strings.TrimSpace(operation.Text) == "" || !strings.Contains(xml, "</root>") {
			continue
		}
		id := fmt.Sprintf("loom-note-%d", time.Now().UnixNano())
		cell := fmt.Sprintf(`<mxCell id="%s" value="%s" style="shape=note;whiteSpace=wrap;html=1;backgroundOutline=1;fillColor=#fef3c7;strokeColor=#f59e0b;fontColor=#422006;" vertex="1" parent="1"><mxGeometry x="60" y="650" width="220" height="90" as="geometry"/></mxCell>`, id, html.EscapeString(operation.Text))
		xml = strings.Replace(xml, "</root>", cell+"</root>", 1)
	}
	return xml
}

func notesTreeText(states []SiteState) string {
	var b strings.Builder
	for _, state := range states {
		fmt.Fprintf(&b, "%s (%s) [%s]\n", state.Site.Name, state.Site.Host, state.Status)
		for _, pane := range state.Discovery.Panes {
			if pane.Agent != "" {
				fmt.Fprintf(&b, "  - %s / %s (%s) pane %s\n", pane.SessionName, pane.Agent, pane.WindowName, pane.PaneID)
			}
		}
	}
	return b.String()
}

func notesDiagramXML(states []SiteState) string {
	var b strings.Builder
	b.WriteString(`<mxGraphModel dx="1200" dy="800" grid="1" gridSize="10" guides="1" tooltips="1" connect="1" arrows="1" fold="1" page="1" pageScale="1" pageWidth="1100" pageHeight="850" math="0" shadow="0"><root><mxCell id="0"/><mxCell id="1" parent="0"/>`)
	n := 0
	for _, state := range states {
		n++
		siteID := fmt.Sprintf("loom-site-%d", n)
		x := 40 + ((n-1)%3)*300
		y := 40 + ((n-1)/3)*180
		b.WriteString(fmt.Sprintf(`<mxCell id="%s" value="%s&#xa;%s" style="rounded=1;whiteSpace=wrap;html=1;fillColor=#1f2937;fontColor=#f8fafc;strokeColor=#64748b;" vertex="1" parent="1"><mxGeometry x="%d" y="%d" width="230" height="70" as="geometry"/></mxCell>`, siteID, html.EscapeString(state.Site.Name), html.EscapeString(state.Status), x, y))
		child := 0
		for _, pane := range state.Discovery.Panes {
			if pane.Agent == "" {
				continue
			}
			child++
			id := fmt.Sprintf("%s-agent-%d", siteID, child)
			b.WriteString(fmt.Sprintf(`<mxCell id="%s" value="%s&#xa;%s" style="rounded=1;whiteSpace=wrap;html=1;fillColor=#0f766e;fontColor=#ecfeff;strokeColor=#5eead4;" vertex="1" parent="1"><mxGeometry x="%d" y="%d" width="190" height="55" as="geometry"/></mxCell>`, id, html.EscapeString(pane.SessionName), html.EscapeString(pane.Agent), x+20+(child%2)*100, y+90+((child-1)/2)*70))
			b.WriteString(fmt.Sprintf(`<mxCell id="%s-edge" style="edgeStyle=orthogonalEdgeStyle;rounded=0;orthogonalLoop=1;jettySize=auto;html=1;strokeColor=#64748b;" edge="1" parent="1" source="%s" target="%s"><mxGeometry relative="1" as="geometry"/></mxCell>`, id, siteID, id))
		}
	}
	b.WriteString(`</root></mxGraphModel>`)
	return b.String()
}

func fallbackNotes(message, xml string, states []SiteState) (string, string) {
	lower := strings.ToLower(strings.TrimSpace(message))
	if strings.HasPrefix(lower, "refresh") || strings.Contains(lower, "show connected") {
		return "Refreshed the diagram from the current Loom tree. Codex was unavailable, so this was applied locally.", xml
	}
	if index := strings.Index(lower, "add note:"); index >= 0 {
		note := strings.TrimSpace(message[index+len("add note:"):])
		if note != "" {
			id := fmt.Sprintf("loom-note-%d", time.Now().UnixNano())
			cell := fmt.Sprintf(`<mxCell id="%s" value="%s" style="shape=note;whiteSpace=wrap;html=1;backgroundOutline=1;fillColor=#fef3c7;strokeColor=#f59e0b;fontColor=#422006;" vertex="1" parent="1"><mxGeometry x="60" y="650" width="220" height="90" as="geometry"/></mxCell>`, id, html.EscapeString(note))
			if strings.Contains(xml, "</root>") {
				return "Added your note locally because Codex was unavailable.", strings.Replace(xml, "</root>", cell+"</root>", 1)
			}
		}
	}
	return "I could not reach the local Codex CLI, so I kept the diagram unchanged. Try ‘refresh diagram’ or ‘add note: …’ once Codex is available.", xml
}
