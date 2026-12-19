package trajectory

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"loom/internal/event"
	"loom/internal/fleet"
	"loom/internal/redact"
	"os"
	"strings"
	"sync"
	"time"
)

// The ingestor maps agent panes to their transcripts, tails the transcripts
// incrementally over one read-only SSH command per site per scan, appends the
// raw lines to the spool and (see trajectory_parse.go) parses them into runs,
// turns, steps and effects.

const (
	EventTranscriptMapping = "transcript_mapping"

	defaultIngestMaxBytes = 2 << 20
	defaultRawMaxBytes    = 256 << 20
	ingestTimeout         = 45 * time.Second
)

type IngestOptions struct {
	// SpoolDir holds raw transcript lines; empty uses a temporary directory
	// removed on Close.
	SpoolDir string
	// MaxBytes caps how much of each transcript is read per scan
	// (LOOM_INGEST_MAX_BYTES, default 2 MB).
	MaxBytes int64
	// Interval between scans; defaults to the manager's scan interval.
	Interval time.Duration
	// Redact replaces secret-looking strings before anything reaches SQLite
	// (LOOM_REDACT, default true).
	Redact bool
	// RawMaxBytes caps the raw spool kept per run (LOOM_RAW_MAX_MB, default
	// 256 MB; negative disables the cap). Beyond it the oldest parsed bytes
	// are dropped and logged as raw_dropped.
	RawMaxBytes int64
	Logger      *slog.Logger
	// Notify is called after new events were written (e.g. to wake Notes
	// viewers).
	Notify func()
}

// PaneMapping is the current pane → transcript mapping of one agent pane.
type PaneMapping struct {
	SiteID     string    `json:"site_id"`
	AgentID    string    `json:"agent_id"`
	PaneKey    string    `json:"pane_key"`
	PaneID     string    `json:"pane_id"`
	Agent      string    `json:"agent,omitempty"`
	Status     string    `json:"status"`
	Path       string    `json:"path,omitempty"`
	Candidates []string  `json:"candidates,omitempty"`
	Error      string    `json:"error,omitempty"`
	Since      time.Time `json:"since"`
}

type Ingestor struct {
	log      *EventLog
	mgr      *fleet.Manager
	runner   fleet.CommandRunner
	spool    *Spool
	tempDir  string
	maxBytes int64
	rawMax   int64
	interval time.Duration
	redact   bool
	logger   *slog.Logger
	notify   func()

	mu       sync.Mutex
	runs     map[string]*Run // open runs by run_id
	busy     map[string]bool // site scans in flight
	mappings map[string]PaneMapping
	lastErr  map[string]string
	wg       sync.WaitGroup
}

func NewIngestor(m *fleet.Manager, l *EventLog, opts IngestOptions) (*Ingestor, error) {
	i := &Ingestor{log: l, mgr: m, runner: m.Runner, maxBytes: opts.MaxBytes, rawMax: opts.RawMaxBytes, interval: opts.Interval, redact: opts.Redact, logger: opts.Logger, notify: opts.Notify,
		runs: map[string]*Run{}, busy: map[string]bool{}, mappings: map[string]PaneMapping{}, lastErr: map[string]string{}}
	if i.maxBytes <= 0 {
		i.maxBytes = defaultIngestMaxBytes
	}
	if i.rawMax == 0 {
		i.rawMax = defaultRawMaxBytes
	}
	if i.interval <= 0 {
		i.interval = m.ScanInterval
	}
	if i.logger == nil {
		i.logger = slog.Default()
	}
	dir := opts.SpoolDir
	if dir == "" {
		d, err := os.MkdirTemp("", "loom-spool-")
		if err != nil {
			return nil, err
		}
		dir, i.tempDir = d, d
	}
	sp, err := NewSpool(dir)
	if err != nil {
		return nil, err
	}
	i.spool = sp
	runs, err := l.OpenRuns(context.Background())
	if err != nil {
		return nil, fmt.Errorf("load runs: %w", err)
	}
	for k := range runs {
		r := runs[k]
		i.runs[r.RunID] = &r
	}
	return i, nil
}

// Start scans every interval until ctx is done. Scans run in their own
// goroutines, one per site at a time, so a slow site never blocks discovery or
// other sites.
func (i *Ingestor) Start(ctx context.Context) {
	i.wg.Add(1)
	go func() {
		defer i.wg.Done()
		first := time.NewTimer(2 * time.Second)
		defer first.Stop()
		t := time.NewTicker(i.interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-first.C:
			case <-t.C:
			}
			i.ScanAll(ctx)
		}
	}()
}

// Close waits for scans to finish and removes a temporary spool.
func (i *Ingestor) Close() {
	i.wg.Wait()
	if i.tempDir != "" {
		_ = os.RemoveAll(i.tempDir)
	}
}

// ScanAll starts a scan of every healthy site that is not already scanning.
func (i *Ingestor) ScanAll(ctx context.Context) {
	for _, st := range i.mgr.Snapshot() {
		if st.Status != "healthy" {
			continue
		}
		i.mu.Lock()
		if i.busy[st.Site.ID] {
			i.mu.Unlock()
			continue
		}
		i.busy[st.Site.ID] = true
		i.mu.Unlock()
		st := st
		i.wg.Add(1)
		go func() {
			defer i.wg.Done()
			defer func() {
				i.mu.Lock()
				delete(i.busy, st.Site.ID)
				i.mu.Unlock()
			}()
			err := i.ScanSite(ctx, st)
			i.mu.Lock()
			msg := ""
			if err != nil {
				msg = err.Error()
			}
			changed := i.lastErr[st.Site.ID] != msg
			i.lastErr[st.Site.ID] = msg
			i.mu.Unlock()
			if changed && err != nil {
				i.logger.Warn("ingest: scan failed", "site", st.Site.ID, "error", err)
			}
		}()
	}
}

// Mappings returns the current pane → transcript mappings.
func (i *Ingestor) Mappings() []PaneMapping {
	i.mu.Lock()
	defer i.mu.Unlock()
	out := make([]PaneMapping, 0, len(i.mappings))
	for _, m := range i.mappings {
		out = append(out, m)
	}
	return out
}

func transcriptAgent(agent string) bool {
	switch agent {
	case "claude", "codex", "grok", "agy":
		return true
	}
	return false
}

func newRunID(siteID, path string, inode uint64) string {
	h := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%d\x00%d", siteID, path, inode, time.Now().UnixNano())))
	return "run-" + hex.EncodeToString(h[:])[:16]
}

// tailAdvance takes the complete lines of a chunk. The offset only advances
// past the last newline; a partial last line is read again next scan. A line
// longer than the whole cap can never complete within one read, so it is
// skipped (skip is set until its newline is seen) rather than stalling the
// run forever.
func tailAdvance(c fileChunk, skip bool, maxBytes int64) (lines []byte, offset int64, skipNext bool) {
	data := c.Data
	consumed := 0
	if skip {
		nl := bytes.IndexByte(data, '\n')
		if nl < 0 {
			return nil, c.Start + int64(len(data)), true
		}
		consumed = nl + 1
		data = data[nl+1:]
	}
	last := bytes.LastIndexByte(data, '\n')
	if last < 0 {
		if consumed == 0 && len(data) > 0 && int64(len(data)) >= maxBytes {
			return nil, c.Start + int64(len(data)), true
		}
		return nil, c.Start + int64(consumed), false
	}
	return data[:last+1], c.Start + int64(consumed+last+1), false
}

type siteMapping struct {
	pane    fleet.Pane
	agentID string
	paneKey string
	res     mapResult
}

// ScanSite maps and tails one site.
func (i *Ingestor) ScanSite(ctx context.Context, st fleet.SiteState) error {
	site := st.Site
	var panes []fleet.Pane
	var req ingestRequest
	for _, p := range st.Discovery.Panes {
		if !transcriptAgent(p.Agent) {
			continue
		}
		req.Panes = append(req.Panes, ingestPane{I: len(panes), Socket: p.Socket, ServerPID: p.ServerPID, PaneID: p.PaneID, PanePID: p.PanePID, CWD: p.CWD})
		panes = append(panes, p)
	}
	req.Files = map[string]ingestFile{}
	i.mu.Lock()
	for _, r := range i.runs {
		if r.SiteID == site.ID {
			req.Files[r.Path] = ingestFile{Offset: r.Offset, Inode: r.Inode}
		}
	}
	i.mu.Unlock()
	if len(req.Panes) == 0 && len(req.Files) == 0 {
		return nil
	}
	req.Marker, req.Cap = newIngestMarker(), i.maxBytes
	cmd, err := ingestCommand(req)
	if err != nil {
		return err
	}
	rctx, cancel := context.WithTimeout(ctx, ingestTimeout)
	defer cancel()
	out, err := i.runner.Run(rctx, site, cmd)
	if err != nil {
		return err
	}
	maps, chunks, err := parseIngestOutput(out, req.Marker)
	if err != nil {
		return err
	}
	return i.apply(ctx, site, panes, maps, chunks)
}

func (i *Ingestor) apply(ctx context.Context, site fleet.Site, panes []fleet.Pane, maps []mapResult, chunks []fileChunk) error {
	now := time.Now().UTC()
	// Pane → transcript. A transcript claimed by two panes (e.g. two Codex
	// panes in one cwd with one active thread) is ambiguous for both.
	owners := map[string]int{}
	for _, r := range maps {
		if r.Status == "exact" {
			owners[r.Path]++
		}
	}
	byPath := map[string]siteMapping{}
	var mapEvents []event.Event
	i.mu.Lock()
	seen := map[string]bool{}
	for _, r := range maps {
		if r.I < 0 || r.I >= len(panes) {
			continue
		}
		p := panes[r.I]
		sm := siteMapping{pane: p, agentID: fleet.SessionNodeID(site.ID, p.Socket, p.SessionName), paneKey: fleet.PaneKeyOf(site.ID, p), res: r}
		if r.Status == "exact" && owners[r.Path] > 1 {
			sm.res.Status, sm.res.Candidates = "ambiguous", []string{r.Path}
		}
		if sm.res.Status == "exact" {
			byPath[r.Path] = sm
		}
		seen[sm.paneKey] = true
		pm := PaneMapping{SiteID: site.ID, AgentID: sm.agentID, PaneKey: sm.paneKey, PaneID: p.PaneID, Agent: r.Agent, Status: sm.res.Status, Path: sm.res.Path, Candidates: sm.res.Candidates, Error: sm.res.Error, Since: now}
		if sm.res.Status != "exact" {
			pm.Path = ""
		}
		old, had := i.mappings[sm.paneKey]
		if had && old.Status == pm.Status && old.Path == pm.Path {
			continue
		}
		i.mappings[sm.paneKey] = pm
		attrs := map[string]any{"status": pm.Status, "pane_key": pm.PaneKey, "agent": p.Agent}
		if pm.Path != "" {
			attrs["path"] = pm.Path
		}
		if len(pm.Candidates) > 0 {
			attrs["candidates"] = pm.Candidates
		}
		if pm.Error != "" {
			attrs["error"] = pm.Error
		}
		mapEvents = append(mapEvents, event.Event{SiteID: site.ID, AgentID: pm.AgentID, PaneID: p.PaneID, Kind: EventTranscriptMapping, Source: "ingest", Text: strings.TrimSpace(pm.Status + " " + pm.Path), Attrs: attrs})
	}
	for k, m := range i.mappings {
		if m.SiteID == site.ID && !seen[k] {
			delete(i.mappings, k)
		}
	}
	openByPath := map[string]*Run{}
	for _, r := range i.runs {
		if r.SiteID == site.ID {
			cp := *r
			openByPath[r.Path] = &cp
		}
	}
	i.mu.Unlock()

	var lastErr error
	wrote := false
	if len(mapEvents) > 0 {
		if err := i.log.ingestTx(ctx, func(tx *sql.Tx, ins *eventInserter) error {
			for _, e := range mapEvents {
				if _, err := ins.insert(ctx, e); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
		wrote = true
	}
	for _, c := range chunks {
		n, err := i.applyChunk(ctx, site, c, openByPath[c.Path], byPath, now)
		if err != nil {
			lastErr = err
			i.logger.Warn("ingest: transcript update failed", "site", site.ID, "path", c.Path, "error", err)
		}
		wrote = wrote || n
	}
	if wrote && i.notify != nil {
		i.notify()
	}
	return lastErr
}

// applyChunk ingests one transcript chunk and reports whether events were
// written.
func (i *Ingestor) applyChunk(ctx context.Context, site fleet.Site, c fileChunk, run *Run, byPath map[string]siteMapping, now time.Time) (bool, error) {
	sm, mapped := byPath[c.Path]
	var ended *Run
	if c.Error != "" {
		if run != nil && !mapped {
			run.Ended = now
			return false, i.commitRun(ctx, run)
		}
		return false, nil
	}
	isNew := false
	if run != nil && (c.Start == 0 && run.Offset > 0 || run.Inode != 0 && c.Inode != run.Inode) {
		// Rotated or truncated: the old run ends, the file starts a new one.
		run.Ended = now
		ended = run
		run = nil
	}
	if run == nil {
		if !mapped {
			if ended != nil {
				return false, i.commitRun(ctx, ended)
			}
			return false, nil
		}
		run = &Run{RunID: newRunID(site.ID, c.Path, c.Inode), SiteID: site.ID, AgentKind: sm.res.Agent, Path: c.Path, Inode: c.Inode, Mapping: "exact", Started: now}
		isNew = true
		if sm.res.CWD != "" {
			// grok and agy transcripts do not record the working directory.
			if b, err := json.Marshal(parseState{CWD: sm.res.CWD}); err == nil {
				run.ParseState = string(b)
			}
		}
	}
	if mapped {
		run.AgentID, run.PaneKey, run.SessionID = sm.agentID, sm.paneKey, sm.res.SessionID
		if run.Title == "" && sm.res.Title != "" {
			// Codex's own thread title, a free native hint.
			run.Title = redact.ClipHeadTail(i.redactText(sm.res.Title), 300)
		}
	}
	lines, offset, skip := tailAdvance(c, run.SkipPartial, i.maxBytes)
	if skip && !run.SkipPartial {
		i.logger.Warn("ingest: skipping transcript line longer than the read cap", "site", site.ID, "path", c.Path, "offset", c.Start, "cap", i.maxBytes)
	}
	size, err := i.spool.Append(site.ID, run.RunID, run.SpoolSize, lines)
	if err != nil {
		return false, err
	}
	run.SpoolSize, run.Offset, run.Inode, run.SkipPartial = size, offset, c.Inode, skip
	if !mapped && c.Start+int64(c.Len) >= c.Size && offset >= c.Size {
		// No pane points at it any more and everything was read: finished.
		run.Ended = now
	}
	var wrote bool
	err = i.log.ingestTx(ctx, func(tx *sql.Tx, ins *eventInserter) error {
		if ended != nil {
			if err := saveRunTx(ctx, tx, *ended); err != nil {
				return err
			}
		}
		if isNew {
			if err := insertRunTx(ctx, tx, *run); err != nil {
				return err
			}
		}
		n, err := i.parseRun(ctx, tx, ins, run)
		if err != nil {
			return err
		}
		wrote = n > 0
		return saveRunTx(ctx, tx, *run)
	})
	if err != nil {
		return false, err
	}
	i.mu.Lock()
	if ended != nil {
		delete(i.runs, ended.RunID)
	}
	if run.Ended.IsZero() {
		i.runs[run.RunID] = run
	} else {
		delete(i.runs, run.RunID)
	}
	i.mu.Unlock()
	if err := i.enforceRawCap(ctx, run); err != nil {
		i.logger.Warn("ingest: raw spool cap failed", "site", site.ID, "run", run.RunID, "error", err)
	}
	return wrote, nil
}

// Spool returns the raw spool (the stenographer discards transcribed ranges).
func (i *Ingestor) Spool() *Spool { return i.spool }

// enforceRawCap drops the oldest parsed bytes of a run's spool beyond the
// LOOM_RAW_MAX_MB cap (cut at a line boundary, never past the parse
// watermark) and logs raw_dropped. The deterministic records stay; the
// stenographer builds its requests from them, not from the raw bytes.
func (i *Ingestor) enforceRawCap(ctx context.Context, run *Run) error {
	if i.rawMax < 0 {
		return nil
	}
	size, base, err := i.spool.Extent(run.SiteID, run.RunID)
	if err != nil || size-base <= i.rawMax {
		return err
	}
	target := min(size-i.rawMax, run.ParsedTo)
	if target <= base {
		return nil
	}
	cut, err := i.spool.lineBoundaryAfter(run.SiteID, run.RunID, target, run.ParsedTo)
	if err != nil {
		return err
	}
	from, to, err := i.spool.Discard(run.SiteID, run.RunID, cut)
	if err != nil || to <= from {
		return err
	}
	i.logger.Warn("ingest: raw spool over cap; dropped oldest bytes", "site", run.SiteID, "run", run.RunID, "from", from, "to", to, "cap", i.rawMax)
	_, err = i.log.Append(ctx, event.Event{SiteID: run.SiteID, AgentID: run.AgentID, PaneID: paneIDFromKey(run.PaneKey), Kind: EventRawDropped, Source: "ingest",
		Text: fmt.Sprintf("dropped %d raw bytes over the %d MB cap", to-from, i.rawMax>>20), Attrs: map[string]any{"run_id": run.RunID, "from": from, "to": to}})
	return err
}

// commitRun saves a run without new bytes (e.g. to end it).
func (i *Ingestor) commitRun(ctx context.Context, run *Run) error {
	err := i.log.ingestTx(ctx, func(tx *sql.Tx, _ *eventInserter) error {
		return saveRunTx(ctx, tx, *run)
	})
	if err != nil {
		return err
	}
	i.mu.Lock()
	if run.Ended.IsZero() {
		i.runs[run.RunID] = run
	} else {
		delete(i.runs, run.RunID)
	}
	i.mu.Unlock()
	return nil
}

// parseRun parses spooled bytes after the run's parse watermark and writes
// the resulting turns, steps, effects and events in the caller's transaction.
func (i *Ingestor) parseRun(ctx context.Context, tx *sql.Tx, ins *eventInserter, run *Run) (int, error) {
	if run.ParsedTo >= run.SpoolSize {
		return 0, nil
	}
	data, err := i.spool.Read(run.SiteID, run.RunID, run.ParsedTo, run.SpoolSize)
	if err != nil {
		return 0, err
	}
	// Only whole lines are parsed (the spool only ever holds whole lines, but
	// be safe against a torn spool after a crash).
	if last := bytes.LastIndexByte(data, '\n'); last < 0 {
		return 0, nil
	} else {
		data = data[:last+1]
	}
	var st parseState
	if run.ParseState != "" {
		if err := json.Unmarshal([]byte(run.ParseState), &st); err != nil {
			st = parseState{}
		}
	}
	p := newTrajParser(run.RunID, run.AgentKind, &st, i.redact)
	p.base = run.ParsedTo
	p.parse(data)
	n, err := applyTrajOps(ctx, tx, ins, run, p.ops)
	if err != nil {
		return n, err
	}
	i.checkParsed(ctx, tx, ins, run, p.ops)
	if p.title != "" {
		run.Title = p.clean(p.title, 300)
	}
	b, err := json.Marshal(&st)
	if err != nil {
		return n, err
	}
	run.ParseState = string(b)
	run.ParsedTo += int64(len(data))
	return n, nil
}

func (i *Ingestor) redactText(s string) string {
	if i.redact {
		return redact.RedactSecrets(s)
	}
	return s
}

// checkParsed runs the checker over the turns a parse touched, in the same
// transaction, so invariant violations are recorded within the scan that
// ingested the step. A checker failure is rolled back to a savepoint and
// logged; it never blocks ingestion.
func (i *Ingestor) checkParsed(ctx context.Context, tx *sql.Tx, ins *eventInserter, run *Run, ops []trajOp) {
	turns := touchedTurns(ops)
	if len(turns) == 0 {
		return
	}
	if _, err := tx.ExecContext(ctx, `SAVEPOINT checker`); err != nil {
		i.logger.Warn("checker: savepoint failed", "error", err)
		return
	}
	if err := checkTurnsTx(ctx, tx, ins, turns); err != nil {
		i.logger.Warn("checker: check failed", "site", run.SiteID, "run", run.RunID, "error", err)
		_, _ = tx.ExecContext(ctx, `ROLLBACK TO checker`)
	}
	_, _ = tx.ExecContext(ctx, `RELEASE checker`)
}
