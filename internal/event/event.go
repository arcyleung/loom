package event

import "time"

type Event struct {
	Seq        int64          `json:"seq"`
	TS         time.Time      `json:"ts"`
	ObservedTS time.Time      `json:"observed_ts"`
	SiteID     string         `json:"site_id,omitempty"`
	AgentID    string         `json:"agent_id,omitempty"`
	PaneID     string         `json:"pane_id,omitempty"`
	Kind       string         `json:"kind"`
	Source     string         `json:"source,omitempty"` // discovery, activity, mcp, ingest, ...
	Actor      string         `json:"actor,omitempty"`  // e.g. MCP client name
	Repo       string         `json:"repo,omitempty"`
	Ref        string         `json:"ref,omitempty"`
	Commit     string         `json:"commit,omitempty"`
	Text       string         `json:"text,omitempty"`
	Truncated  bool           `json:"truncated,omitempty"`
	Attrs      map[string]any `json:"attrs,omitempty"`
}

// Event kinds recorded by the head.
const (
	EventSend         = "send"
	EventAsk          = "ask"
	EventReply        = "reply"
	EventTimeout      = "timeout"
	EventActivity     = "activity"
	EventCWD          = "cwd"
	EventTitle        = "title"
	EventTag          = "tag"
	EventSessionStart = "session_start"
	EventSessionEnd   = "session_end"
	EventSiteStatus   = "site_status"
	EventSettings     = "settings"
	EventHealth       = "health"       // a node's periodic resource sample
	EventAgentHealth  = "agent_health" // the same sample, for one agent
)
