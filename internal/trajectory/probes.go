package trajectory

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"loom/internal/event"
	"loom/internal/fleet"
	"loom/internal/redact"
	"net"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Probes run on a site over their own SSH exec through the CommandRunner,
// never inside tmux, and only ever read state. Each probe kind maps to one
// fixed command whose arguments are validated (probe_spec.go), resolved to
// absolute paths and shell-quoted. All probes due on one site run as one SSH
// command, framed by a random marker (like captureSite).
//
// Scheduling (Prober): postcondition probes run once after their turn ended
// and again on later passes while the result is unknown (up to
// probeMaxAttempts); invariant probes run every LOOM_PROBE_EVERY per agent.
// At most LOOM_PROBE_CONCURRENCY probe commands run per site at a time.

const (
	EventProbe = "probe"

	defaultProbeEvery       = 5 * time.Minute
	defaultProbeConcurrency = 2
	defaultProbeTick        = 15 * time.Second
	probeTimeout            = 30 * time.Second
	probeMaxAttempts        = 5
	probeMaxSHA256Bytes     = 256 << 20
	probeOutputClip         = 1024
)

// probeCommand is the fixed read-only command for a probe whose path (if
// any) is already resolved to an absolute path.
func probeCommand(p ProbeSpec, resolved string) string {
	q := fleet.ShellQuote(resolved)
	switch p.Kind {
	case ProbeFileExists:
		return "test -e " + q
	case ProbeFileSHA256:
		return fmt.Sprintf(`if [ ! -e %s ]; then echo LOOM_MISSING; elif [ "$(stat -c %%s -- %s 2>/dev/null || echo 0)" -gt %d ]; then echo LOOM_TOO_BIG; else sha256sum -- %s; fi`, q, q, probeMaxSHA256Bytes, q)
	case ProbePortListening:
		return "ss -ltnH 2>/dev/null || ss -ltn"
	case ProbeProcessRunning:
		return "pgrep -af -- " + fleet.ShellQuote(p.Pattern)
	case ProbeGitHead:
		return "git -C " + q + " rev-parse HEAD"
	case ProbeGitClean:
		// No optional locks: status must not refresh (write) the index.
		return "GIT_OPTIONAL_LOCKS=0 git -C " + q + " status --porcelain"
	case ProbeHTTPOK:
		// -q ignores ~/.curlrc; no proxy, no redirects, http(s) only.
		return "curl -q -fsS -m 5 -o /dev/null -w '%{http_code}' --noproxy '*' --proto =http,https " + fleet.ShellQuote(p.URL)
	}
	return ""
}

// probeItem is one probe to run, with the cwd its relative paths resolve
// against.
type probeItem struct {
	Spec ProbeSpec
	CWD  string
}

// ProbeResult is the outcome of one probe run.
type ProbeResult struct {
	Probe    ProbeSpec      `json:"probe"`
	Result   string         `json:"result"`
	Reason   string         `json:"reason"`
	Path     string         `json:"path,omitempty"`
	Output   string         `json:"output,omitempty"`
	Detail   map[string]any `json:"detail,omitempty"`
	Seq      int64          `json:"seq,omitempty"`
	SiteID   string         `json:"site_id,omitempty"`
	AgentID  string         `json:"agent_id,omitempty"`
	Command  string         `json:"command,omitempty"`
	Duration string         `json:"duration,omitempty"`
}

type probeRaw struct {
	Out  string
	RC   int
	Done bool
}

func newProbeMarker() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "LOOMPRB" + hex.EncodeToString(b)
}

// buildProbeBatch frames each command's output between begin and rc lines.
func buildProbeBatch(marker string, cmds []string) string {
	var b strings.Builder
	for i, c := range cmds {
		fmt.Fprintf(&b, "printf '%s|%d|begin\\n'; %s 2>&1; printf '\\n%s|%d|rc=%%s\\n' \"$?\"; ", marker, i, c, marker, i)
	}
	b.WriteString("true")
	return b.String()
}

func parseProbeBatch(out []byte, marker string, n int) []probeRaw {
	res := make([]probeRaw, n)
	cur := -1
	var buf []string
	for _, line := range strings.Split(string(out), "\n") {
		if rest, ok := strings.CutPrefix(line, marker+"|"); ok {
			idx, tail, _ := strings.Cut(rest, "|")
			i, err := strconv.Atoi(idx)
			if err != nil || i < 0 || i >= n {
				continue
			}
			if tail == "begin" {
				cur, buf = i, nil
				continue
			}
			if rc, ok := strings.CutPrefix(tail, "rc="); ok && i == cur {
				res[i].RC, _ = strconv.Atoi(strings.TrimSpace(rc))
				res[i].Out = strings.TrimRight(strings.Join(buf, "\n"), "\n")
				res[i].Done = true
				cur, buf = -1, nil
			}
			continue
		}
		if cur >= 0 {
			buf = append(buf, line)
		}
	}
	return res
}

// listenSocket is one local address from `ss -ltn`.
type listenSocket struct {
	Host string
	Port int
}

// parseSSListen reads the local address column of `ss -ltn[H]` output:
// "LISTEN 0 4096 127.0.0.1:8010 0.0.0.0:*", "[::]:22", "*:80",
// "127.0.0.53%lo:53". A header line is skipped.
func parseSSListen(out string) []listenSocket {
	var socks []listenSocket
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 4 || f[0] == "State" {
			continue
		}
		local := f[3]
		i := strings.LastIndexByte(local, ':')
		if i < 0 {
			continue
		}
		port, err := strconv.Atoi(local[i+1:])
		if err != nil {
			continue
		}
		host := strings.Trim(local[:i], "[]")
		if z := strings.IndexByte(host, '%'); z >= 0 {
			host = host[:z]
		}
		socks = append(socks, listenSocket{Host: host, Port: port})
	}
	return socks
}

func wildcardHost(h string) bool { return h == "*" || h == "0.0.0.0" || h == "::" }

// matchListen finds a socket listening on port, reachable at addr (a
// wildcard listener accepts any address).
func matchListen(socks []listenSocket, port int, addr string) (listenSocket, bool) {
	want := net.ParseIP(addr)
	for _, s := range socks {
		if s.Port != port {
			continue
		}
		if addr == "" || wildcardHost(s.Host) {
			return s, true
		}
		if ip := net.ParseIP(s.Host); ip != nil && want != nil && ip.Equal(want) {
			return s, true
		}
	}
	return listenSocket{}, false
}

var sha256Line = regexp.MustCompile(`^([0-9a-f]{64})\s`)

func clipProbeOutput(s string) string {
	return redact.ClipHeadTail(redact.RedactSecrets(s), probeOutputClip)
}

// interpretProbe turns a probe's output and exit status into a result.
func interpretProbe(p ProbeSpec, raw probeRaw, marker string) ProbeResult {
	r := ProbeResult{Probe: p, Result: ResultUnknown}
	if !raw.Done {
		r.Reason = "no result (the probe command did not finish)"
		return r
	}
	out := raw.Out
	r.Output = clipProbeOutput(out)
	if raw.RC == 126 || raw.RC == 127 {
		r.Reason = fmt.Sprintf("command not available on the site (exit %d)", raw.RC)
		return r
	}
	firstLine := strings.TrimSpace(strings.SplitN(out, "\n", 2)[0])
	set := func(result, reason string) ProbeResult { r.Result, r.Reason = result, reason; return r }
	switch p.Kind {
	case ProbeFileExists:
		switch raw.RC {
		case 0:
			return set(ResultPass, "exists")
		case 1:
			return set(ResultFail, "does not exist")
		}
	case ProbeFileSHA256:
		switch {
		case firstLine == "LOOM_MISSING":
			return set(ResultFail, "does not exist")
		case firstLine == "LOOM_TOO_BIG":
			return set(ResultUnknown, fmt.Sprintf("larger than %d MiB; not hashed", probeMaxSHA256Bytes>>20))
		case raw.RC == 0:
			if m := sha256Line.FindStringSubmatch(out); m != nil {
				r.Detail = map[string]any{"sha256": m[1]}
				r.Output = ""
				if p.SHA == "" {
					return set(ResultPass, "sha256 "+m[1])
				}
				if m[1] == p.SHA {
					return set(ResultPass, "sha256 matches")
				}
				return set(ResultFail, "sha256 is "+m[1])
			}
		}
	case ProbePortListening:
		if raw.RC != 0 {
			return set(ResultUnknown, fmt.Sprintf("ss failed (exit %d)", raw.RC))
		}
		socks := parseSSListen(out)
		r.Output = ""
		where := strconv.Itoa(p.Port)
		if p.Addr != "" {
			where = net.JoinHostPort(p.Addr, where)
		}
		if s, ok := matchListen(socks, p.Port, p.Addr); ok {
			r.Detail = map[string]any{"listener": net.JoinHostPort(s.Host, strconv.Itoa(s.Port))}
			return set(ResultPass, "listening on "+net.JoinHostPort(s.Host, strconv.Itoa(s.Port)))
		}
		return set(ResultFail, fmt.Sprintf("nothing listening on %s (%d listening sockets)", where, len(socks)))
	case ProbeProcessRunning:
		if raw.RC > 1 {
			break
		}
		// The probing shell's own command line contains the pattern and the
		// marker; drop it (and any forked copy of it).
		var procs []string
		for _, line := range strings.Split(out, "\n") {
			if line = strings.TrimSpace(line); line != "" && !strings.Contains(line, marker) {
				procs = append(procs, line)
			}
		}
		if len(procs) == 0 {
			r.Output = ""
			return set(ResultFail, "no matching process")
		}
		r.Output = clipProbeOutput(strings.Join(procs[:min(len(procs), 10)], "\n"))
		return set(ResultPass, fmt.Sprintf("%d matching process(es)", len(procs)))
	case ProbeGitHead:
		switch raw.RC {
		case 0:
			head := strings.ToLower(firstLine)
			r.Detail = map[string]any{"head": head}
			if p.SHA == "" {
				return set(ResultPass, "HEAD "+head)
			}
			if strings.HasPrefix(head, p.SHA) {
				return set(ResultPass, "HEAD matches")
			}
			return set(ResultFail, "HEAD is "+head)
		case 128:
			return set(ResultFail, "not a git repository: "+redact.ClipHead(firstLine, 200))
		}
	case ProbeGitClean:
		switch raw.RC {
		case 0:
			if strings.TrimSpace(out) == "" {
				return set(ResultPass, "clean")
			}
			n := len(strings.Split(strings.TrimSpace(out), "\n"))
			return set(ResultFail, fmt.Sprintf("%d changed path(s)", n))
		case 128:
			return set(ResultFail, "not a git repository: "+redact.ClipHead(firstLine, 200))
		}
	case ProbeHTTPOK:
		code := strings.TrimSpace(strings.SplitN(out, "\n", 2)[0])
		if len(code) > 3 {
			code = code[:3]
		}
		switch raw.RC {
		case 0:
			return set(ResultPass, "HTTP "+code)
		case 22:
			return set(ResultFail, "HTTP error "+strings.TrimSpace(lastLine(out)))
		case 7:
			return set(ResultFail, "connection refused")
		case 28:
			return set(ResultFail, "timed out")
		default:
			return set(ResultFail, fmt.Sprintf("curl exit %d: %s", raw.RC, redact.ClipHead(lastLine(out), 200)))
		}
	}
	return set(ResultUnknown, fmt.Sprintf("unexpected exit %d: %s", raw.RC, redact.ClipHead(firstLine, 200)))
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		return s[i+1:]
	}
	return s
}

// runProbeBatch resolves, deduplicates and runs probes on one site as one
// SSH command. Probes whose paths cannot be resolved are unknown without
// running anything.
func runProbeBatch(ctx context.Context, runner fleet.CommandRunner, site fleet.Site, items []probeItem) []ProbeResult {
	results := make([]ProbeResult, len(items))
	var cmds []string
	cmdIndex := map[string]int{}
	slot := make([]int, len(items))
	for i, it := range items {
		results[i] = ProbeResult{Probe: it.Spec, Result: ResultUnknown, SiteID: site.ID}
		slot[i] = -1
		resolved := ""
		if it.Spec.Path != "" {
			p, err := resolveProbePath(it.Spec.Path, it.CWD)
			if err != nil {
				results[i].Reason = err.Error()
				continue
			}
			resolved = p
			results[i].Path = p
		}
		cmd := probeCommand(it.Spec, resolved)
		if cmd == "" {
			results[i].Reason = "unknown probe kind"
			continue
		}
		results[i].Command = cmd
		j, ok := cmdIndex[cmd]
		if !ok {
			j = len(cmds)
			cmdIndex[cmd] = j
			cmds = append(cmds, cmd)
		}
		slot[i] = j
	}
	if len(cmds) == 0 {
		return results
	}
	marker := newProbeMarker()
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	start := time.Now()
	out, err := runner.Run(ctx, site, buildProbeBatch(marker, cmds))
	took := time.Since(start).Round(time.Millisecond).String()
	raws := parseProbeBatch(out, marker, len(cmds))
	for i, it := range items {
		if slot[i] < 0 {
			continue
		}
		res := interpretProbe(it.Spec, raws[slot[i]], marker)
		if err != nil && !raws[slot[i]].Done {
			res.Reason = "ssh failed: " + redact.ClipHead(err.Error(), 300)
		}
		res.SiteID, res.Path, res.Command, res.Duration = site.ID, results[i].Path, results[i].Command, took
		results[i] = res
	}
	return results
}

// ProberOptions configures the probe scheduler.
type ProberOptions struct {
	Every       time.Duration // invariant probe interval per agent (LOOM_PROBE_EVERY)
	Concurrency int           // probe commands in flight per site (LOOM_PROBE_CONCURRENCY)
	Tick        time.Duration // how often due probes are looked for
	Logger      *slog.Logger
	Notify      func()
}

// Prober schedules probes and stores their results as checks.
type Prober struct {
	log    *EventLog
	mgr    *fleet.Manager
	runner fleet.CommandRunner
	opts   ProberOptions

	mu   sync.Mutex
	sems map[string]chan struct{}
	busy bool
	wg   sync.WaitGroup
}

func NewProber(m *fleet.Manager, l *EventLog, opts ProberOptions) *Prober {
	if opts.Every <= 0 {
		opts.Every = defaultProbeEvery
	}
	if opts.Concurrency <= 0 {
		opts.Concurrency = defaultProbeConcurrency
	}
	if opts.Tick <= 0 {
		opts.Tick = defaultProbeTick
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	return &Prober{log: l, mgr: m, runner: m.Runner, opts: opts, sems: map[string]chan struct{}{}}
}

// Start runs a scheduling pass every Tick until ctx is done.
func (p *Prober) Start(ctx context.Context) {
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		t := time.NewTicker(p.opts.Tick)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			if err := p.Pass(ctx); err != nil && ctx.Err() == nil {
				p.opts.Logger.Warn("probes: pass failed", "error", err)
			}
		}
	}()
}

// Close waits for the scheduler to stop.
func (p *Prober) Close() { p.wg.Wait() }

func (p *Prober) sem(siteID string) chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	s, ok := p.sems[siteID]
	if !ok {
		s = make(chan struct{}, p.opts.Concurrency)
		p.sems[siteID] = s
	}
	return s
}

// run runs a batch on a site under the site's concurrency limit.
func (p *Prober) run(ctx context.Context, site fleet.Site, items []probeItem) []ProbeResult {
	sem := p.sem(site.ID)
	select {
	case sem <- struct{}{}:
	case <-ctx.Done():
		out := make([]ProbeResult, len(items))
		for i, it := range items {
			out[i] = ProbeResult{Probe: it.Spec, Result: ResultUnknown, Reason: "cancelled", SiteID: site.ID}
		}
		return out
	}
	defer func() { <-sem }()
	return runProbeBatch(ctx, p.runner, site, items)
}

func (p *Prober) healthySite(siteID string) (fleet.Site, bool) {
	for _, st := range p.mgr.Snapshot() {
		if st.Site.ID == siteID {
			return st.Site, st.Status == "healthy"
		}
	}
	return fleet.Site{}, false
}

// probeJob is one contract probe to run for a subject, and how to store it.
type probeJob struct {
	contract Contract
	subj     checkSubject
	cwd      string
	attempts int
}

func probeText(r ProbeResult) string {
	b, _ := json.Marshal(r.Probe)
	return string(b) + " " + r.Result + ": " + r.Reason
}

func probeEvent(r ProbeResult, actor, contractID string) event.Event {
	attrs := map[string]any{"probe": r.Probe, "result": r.Result, "reason": r.Reason}
	if r.Path != "" {
		attrs["path"] = r.Path
	}
	if r.Output != "" {
		attrs["output"] = r.Output
	}
	for k, v := range r.Detail {
		attrs[k] = v
	}
	if contractID != "" {
		attrs["contract_id"] = contractID
	}
	return event.Event{SiteID: r.SiteID, AgentID: r.AgentID, Kind: EventProbe, Source: "probe", Actor: actor, Text: probeText(r), Attrs: attrs}
}

// storeProbeResults writes probe results into checks. A probe event is
// logged (and becomes the evidence) when the result is new or changed, and
// always for postconditions; an unchanged invariant result keeps its earlier
// evidence and only refreshes checked_at.
func (p *Prober) storeProbeResults(ctx context.Context, jobs []probeJob, results []ProbeResult, actor string) error {
	return p.log.ingestTx(ctx, func(tx *sql.Tx, ins *eventInserter) error {
		for i, j := range jobs {
			r := &results[i]
			r.AgentID = j.subj.AgentID
			var oldResult string
			var oldSeq sql.NullInt64
			_ = tx.QueryRowContext(ctx, `SELECT result, evidence_seq FROM checks WHERE contract_id = ? AND agent_id = ? AND turn_id = ?`, j.contract.ID, j.subj.AgentID, j.subj.TurnID).Scan(&oldResult, &oldSeq)
			seq := oldSeq.Int64
			if oldResult != r.Result || j.contract.Kind != KindInvariant || seq == 0 {
				e, err := ins.insert(ctx, probeEvent(*r, actor, j.contract.ID))
				if err != nil {
					return err
				}
				seq = e.Seq
			}
			r.Seq = seq
			detail := map[string]any{"probe": r.Probe}
			if r.Path != "" {
				detail["path"] = r.Path
			}
			if r.Output != "" {
				detail["output"] = r.Output
			}
			for k, v := range r.Detail {
				detail[k] = v
			}
			attempts := j.attempts + 1
			if j.contract.Kind == KindInvariant {
				attempts = 0
			}
			if err := storeCheck(ctx, tx, ins, j.contract, j.subj, verdict{Result: r.Result, Seq: seq, Reason: r.Reason, Detail: detail}, attempts, true); err != nil {
				return err
			}
		}
		return nil
	})
}

// runJobs groups jobs by site, runs each site's batch (sites in parallel)
// and stores the results.
func (p *Prober) runJobs(ctx context.Context, jobs []probeJob, actor string) ([]ProbeResult, error) {
	results := make([]ProbeResult, len(jobs))
	bySite := map[string][]int{}
	for i, j := range jobs {
		bySite[j.subj.SiteID] = append(bySite[j.subj.SiteID], i)
	}
	var wg sync.WaitGroup
	for siteID, idx := range bySite {
		site, healthy := p.healthySite(siteID)
		if !healthy {
			for _, i := range idx {
				results[i] = ProbeResult{Probe: *jobs[i].contract.clause.Probe, Result: ResultUnknown, Reason: "site " + siteID + " is not reachable", SiteID: siteID}
			}
			continue
		}
		wg.Add(1)
		go func(site fleet.Site, idx []int) {
			defer wg.Done()
			items := make([]probeItem, len(idx))
			for k, i := range idx {
				items[k] = probeItem{Spec: *jobs[i].contract.clause.Probe, CWD: jobs[i].cwd}
			}
			for k, r := range p.run(ctx, site, items) {
				results[idx[k]] = r
			}
		}(site, idx)
	}
	wg.Wait()
	if err := p.storeProbeResults(ctx, jobs, results, actor); err != nil {
		return results, err
	}
	if p.opts.Notify != nil {
		p.opts.Notify()
	}
	return results, nil
}

// Pass runs every probe that is due: postcondition probes of ended turns
// that are still unknown, and invariant probes not run within Every.
func (p *Prober) Pass(ctx context.Context) error {
	p.mu.Lock()
	if p.busy {
		p.mu.Unlock()
		return nil
	}
	p.busy = true
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.busy = false
		p.mu.Unlock()
	}()
	jobs, err := p.dueJobs(ctx, time.Now().UTC())
	if err != nil || len(jobs) == 0 {
		return err
	}
	_, err = p.runJobs(ctx, jobs, "scheduler")
	return err
}

func (p *Prober) retryDelay() time.Duration { return max(p.opts.Tick, time.Minute) }

func (p *Prober) dueJobs(ctx context.Context, now time.Time) ([]probeJob, error) {
	var jobs []probeJob
	// Postconditions and outputs (turn, step and standing post contracts)
	// of ended turns.
	rows, err := p.log.r.QueryContext(ctx, `SELECT ch.agent_id, ch.site_id, ch.turn_id, ch.attempts, ch.checked_at, t.cwd, `+prefixCols("c.", contractColumns)+`
		FROM checks ch JOIN contracts c USING (contract_id) JOIN turns t ON t.turn_id = ch.turn_id
		WHERE ch.result = ? AND ch.turn_id <> '' AND t.ended IS NOT NULL AND c.kind IN (?, ?, ?) AND c.status <> ?
		  AND c.clause LIKE '{"probe":%' AND ch.attempts < ?`,
		ResultUnknown, KindPost, KindExpects, KindOutput, StatusRejected, probeMaxAttempts)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var j probeJob
		var checked string
		dest := []any{&j.subj.AgentID, &j.subj.SiteID, &j.subj.TurnID, &j.attempts, &checked, &j.cwd}
		c, err := scanContract(multiScanner{rows, dest})
		if err != nil {
			rows.Close()
			return nil, err
		}
		j.contract = c
		if c.clause.Probe == nil {
			continue
		}
		if t, _ := time.Parse(tsLayout, checked); j.attempts > 0 && now.Sub(t) < p.retryDelay() {
			continue
		}
		jobs = append(jobs, j)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Invariant probes, per live agent.
	invs, err := p.log.activeProbeInvariants(ctx)
	if err != nil || len(invs) == 0 {
		return jobs, err
	}
	last := map[string]time.Time{}
	rows, err = p.log.r.QueryContext(ctx, `SELECT ch.contract_id, ch.agent_id, ch.checked_at FROM checks ch JOIN contracts c USING (contract_id) WHERE ch.turn_id = '' AND c.kind = ?`, KindInvariant)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var cid, aid, checked string
		if err := rows.Scan(&cid, &aid, &checked); err != nil {
			rows.Close()
			return nil, err
		}
		last[cid+"\x00"+aid], _ = time.Parse(tsLayout, checked)
	}
	rows.Close()
	for _, a := range p.mgr.Agents("") {
		for _, c := range invs {
			if (c.Scope == ScopeAgent && c.ScopeRef != a.AgentID) || (c.Scope == ScopeSite && c.ScopeRef != a.SiteID) {
				continue
			}
			if t, ok := last[c.ID+"\x00"+a.AgentID]; ok && now.Sub(t) < p.opts.Every {
				continue
			}
			jobs = append(jobs, probeJob{contract: c, subj: checkSubject{AgentID: a.AgentID, SiteID: a.SiteID}, cwd: a.CWD})
		}
	}
	return jobs, nil
}

// activeProbeInvariants lists enforced invariants whose clause is a probe.
func (l *EventLog) activeProbeInvariants(ctx context.Context) ([]Contract, error) {
	rows, err := l.r.QueryContext(ctx, `SELECT `+contractColumns+` FROM contracts WHERE kind = ? AND status IN (?, ?) AND clause LIKE '{"probe":%'`, KindInvariant, StatusAccepted, StatusEdited)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Contract
	for rows.Next() {
		c, err := scanContract(rows)
		if err != nil {
			return nil, err
		}
		if c.clause.Probe != nil {
			out = append(out, c)
		}
	}
	return out, rows.Err()
}

// multiScanner scans leading extra columns into dest and the rest into the
// wrapped call's targets.
type multiScanner struct {
	rows *sql.Rows
	dest []any
}

func (m multiScanner) Scan(targets ...any) error {
	return m.rows.Scan(append(append([]any{}, m.dest...), targets...)...)
}

func prefixCols(prefix, cols string) string {
	parts := strings.Split(cols, ", ")
	for i, c := range parts {
		if strings.HasPrefix(c, "coalesce(") {
			parts[i] = "coalesce(" + prefix + strings.TrimPrefix(c, "coalesce(")
		} else if !strings.Contains(c, "(") {
			parts[i] = prefix + c
		}
	}
	return strings.Join(parts, ", ")
}

// RunAdhoc runs one probe now on an agent's site (relative paths resolve
// against the agent's cwd) or, without an agent, on a site with absolute
// paths only. The result is logged as a probe event, which it returns as
// seq, but it is not tied to any contract.
func (p *Prober) RunAdhoc(ctx context.Context, agentID, paneID, siteID string, spec ProbeSpec, actor string) (ProbeResult, error) {
	var site fleet.Site
	cwd := ""
	if agentID != "" {
		a, err := p.mgr.ResolveAgent(agentID, paneID)
		if err != nil {
			return ProbeResult{}, err
		}
		site, cwd, siteID = a.Site, a.CWD, a.SiteID
	} else {
		if siteID == "" {
			return ProbeResult{}, fmt.Errorf("agent_id or site_id is required")
		}
		s, healthy := p.healthySite(siteID)
		if s.ID == "" {
			return ProbeResult{}, fmt.Errorf("no site %q", siteID)
		}
		if !healthy {
			return ProbeResult{}, fmt.Errorf("site %s is not reachable", siteID)
		}
		site = s
	}
	r := p.run(ctx, site, []probeItem{{Spec: spec, CWD: cwd}})[0]
	r.AgentID = agentID
	evs, err := p.log.Append(ctx, probeEvent(r, actor, ""))
	if err != nil {
		return r, err
	}
	r.Seq = evs[0].Seq
	if p.opts.Notify != nil {
		p.opts.Notify()
	}
	return r, nil
}

// RunContract runs a contract's probe now and stores the check. Invariants
// need an agent (taken from an agent-scoped contract when not given);
// postconditions run for the contract's turn, or for turnID when the
// contract is a standing one.
func (p *Prober) RunContract(ctx context.Context, contractID, agentID, turnID, actor string) (ProbeResult, error) {
	c, err := p.log.GetContract(ctx, contractID)
	if err != nil {
		return ProbeResult{}, err
	}
	if c.clause.Probe == nil {
		return ProbeResult{}, fmt.Errorf("contract %s is not a probe", c.ID)
	}
	if c.Status == StatusRejected {
		return ProbeResult{}, fmt.Errorf("contract %s is rejected", c.ID)
	}
	var job probeJob
	job.contract = c
	if c.Kind == KindInvariant {
		if agentID == "" && c.Scope == ScopeAgent {
			agentID = c.ScopeRef
		}
		if agentID == "" {
			return ProbeResult{}, fmt.Errorf("agent_id is required to run an invariant probe")
		}
		a, err := p.mgr.ResolveAgent(agentID, "")
		if err != nil {
			return ProbeResult{}, err
		}
		if (c.Scope == ScopeAgent && c.ScopeRef != a.AgentID) || (c.Scope == ScopeSite && c.ScopeRef != a.SiteID) {
			return ProbeResult{}, fmt.Errorf("contract %s does not apply to %s", c.ID, a.AgentID)
		}
		job.subj, job.cwd = checkSubject{AgentID: a.AgentID, SiteID: a.SiteID}, a.CWD
	} else {
		if c.TurnID != "" && (c.Scope == ScopeTurn || c.Scope == ScopeStep) {
			turnID = c.TurnID
		}
		if turnID == "" {
			return ProbeResult{}, fmt.Errorf("turn_id is required to run a standing postcondition probe")
		}
		err := p.log.r.QueryRowContext(ctx, `SELECT r.agent_id, r.site_id, t.cwd, coalesce((SELECT attempts FROM checks WHERE contract_id = ? AND turn_id = t.turn_id), 0)
			FROM turns t JOIN runs r USING (run_id) WHERE t.turn_id = ?`, c.ID, turnID).Scan(&job.subj.AgentID, &job.subj.SiteID, &job.cwd, &job.attempts)
		if err != nil {
			return ProbeResult{}, fmt.Errorf("no turn %q", turnID)
		}
		job.subj.TurnID = turnID
	}
	res, err := p.runJobs(ctx, []probeJob{job}, actor)
	if err != nil {
		return ProbeResult{}, err
	}
	return res[0], nil
}
