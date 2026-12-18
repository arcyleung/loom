package trajectory

import (
	"database/sql"

	"loom/internal/fleet"
)

// Test-only accessors for the HTTP/MCP integration tests in the external test
// package, which cannot reach unexported fields.

// ReadDB returns the event log's read-only connection pool.
func (l *EventLog) ReadDB() *sql.DB { return l.r }

// SetRunner replaces the command runner the prober uses for probes.
func (p *Prober) SetRunner(r fleet.CommandRunner) { p.runner = r }

// RecordError records a stenographer job failure as a failed pass would.
func (s *Stenographer) RecordError(agentID, jobID string, err error) {
	s.recordError(agentID, jobID, err)
}
