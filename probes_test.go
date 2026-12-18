package loom

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"loom/internal/fleet"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseProbeValidation(t *testing.T) {
	good := map[string]string{
		`{"file_exists":"/srv/app/serve.sh"}`:                         `{"file_exists":"/srv/app/serve.sh"}`,
		`{"file_exists":"$cwd/serve.sh"}`:                             `{"file_exists":"$cwd/serve.sh"}`,
		`{"file_sha256":["a.bin","` + strings.Repeat("A", 64) + `"]}`: `{"file_sha256":["a.bin","` + strings.Repeat("a", 64) + `"]}`,
		`{"file_sha256":["a.bin"]}`:                                   `{"file_sha256":"a.bin"}`,
		`{"port_listening":{"port":8010,"addr":"127.0.0.1"}}`:         `{"port_listening":{"addr":"127.0.0.1","port":8010}}`,
		`{"port_listening":{"port":22,"addr":"[::1]"}}`:               `{"port_listening":{"addr":"::1","port":22}}`,
		`{"port_listening":{"port":22,"addr":"*"}}`:                   `{"port_listening":{"port":22}}`,
		`{"process_running":"uvicorn .*:8010"}`:                       `{"process_running":"uvicorn .*:8010"}`,
		`{"git_head":["$cwd","abc1234"]}`:                             `{"git_head":["$cwd","abc1234"]}`,
		`{"git_head":"/r"}`:                                           `{"git_head":"/r"}`,
		`{"git_clean":"$cwd"}`:                                        `{"git_clean":"$cwd"}`,
		`{"http_ok":"http://127.0.0.1:8010/health"}`:                  `{"http_ok":"http://127.0.0.1:8010/health"}`,
		`{"http_ok":"https://localhost/"}`:                            `{"http_ok":"https://localhost/"}`,
		`{"http_ok":"http://[::1]:8080/x?y=1"}`:                       `{"http_ok":"http://[::1]:8080/x?y=1"}`,
		// Shell metacharacters are valid file names; quoting neutralises them.
		`{"file_exists":"/tmp/a'; rm -rf / #"}`: `{"file_exists":"/tmp/a'; rm -rf / #"}`,
	}
	for in, want := range good {
		p, err := ParseProbe(json.RawMessage(in))
		if err != nil {
			t.Errorf("%s: %v", in, err)
			continue
		}
		if b, _ := json.Marshal(p); string(b) != want {
			t.Errorf("%s: canonical %s, want %s", in, b, want)
		}
	}
	bad := []string{
		`{"shell":"id"}`, `{"exec":"id"}`, `{}`, `{"file_exists":"/a","git_clean":"/b"}`,
		`{"file_exists":""}`, `{"file_exists":"~/x"}`, `{"file_exists":"$HOME/x"}`, `{"file_exists":"$cwdx"}`, `{"file_exists":"a\u0000b"}`, `{"file_exists":"a\nb"}`, `{"file_exists":7}`,
		`{"file_sha256":["a","abc"]}`, `{"file_sha256":["a","` + strings.Repeat("g", 64) + `"]}`, `{"file_sha256":["a","b","c"]}`,
		`{"git_head":["/r","xyz"]}`, `{"git_head":["/r","12"]}`,
		`{"port_listening":{"port":0}}`, `{"port_listening":{"port":70000}}`, `{"port_listening":{"port":8010,"addr":"evil; rm -rf /"}}`, `{"port_listening":{"port":8010,"extra":1}}`, `{"port_listening":8010}`, `{"port_listening":{"port":1.5}}`,
		`{"process_running":""}`, `{"process_running":"("}`, `{"process_running":"a\nb"}`, `{"process_running":"` + strings.Repeat("x", 201) + `"}`,
		`{"http_ok":"http://example.com/"}`, `{"http_ok":"http://127.0.0.1.nip.io/"}`, `{"http_ok":"http://localhost@203.0.113.9/"}`, `{"http_ok":"http://user:pw@127.0.0.1/"}`,
		`{"http_ok":"file:///etc/passwd"}`, `{"http_ok":"gopher://127.0.0.1/"}`, `{"http_ok":"http://[::2]/"}`, `{"http_ok":"http://2130706433/"}`, `{"http_ok":"http://127.0.0.1:99999/"}`,
		`{"http_ok":"http://localhost./"}`, `{"http_ok":"http://127.0.0.1/ -o /tmp/x"}`, `{"http_ok":"http://127.0.0.1:80a/"}`, `{"http_ok":"//127.0.0.1/"}`,
	}
	for _, b := range bad {
		if _, err := ParseProbe(json.RawMessage(b)); err == nil {
			t.Errorf("%s: accepted", b)
		}
	}
}

func TestProbeCommandsQuoteArguments(t *testing.T) {
	for _, s := range []string{`{"file_exists":"/tmp/a'; touch pwned; '"}`, `{"git_clean":"/tmp/$(touch pwned)"}`, `{"process_running":"x'; touch pwned #"}`, `{"http_ok":"http://127.0.0.1/a'b"}`} {
		p, err := ParseProbe(json.RawMessage(s))
		if err != nil {
			t.Fatal(err)
		}
		resolved := ""
		if p.Path != "" {
			resolved, _ = resolveProbePath(p.Path, "/w")
		}
		cmd := probeCommand(p, resolved)
		if strings.Contains(cmd, "tmux") || cmd == "" {
			t.Fatalf("command %q", cmd)
		}
		// Every user-supplied value appears only inside single quotes.
		arg := resolved + p.Pattern + p.URL
		if !strings.Contains(cmd, fleet.ShellQuote(arg)) {
			t.Fatalf("%s: %q does not contain the quoted argument %q", s, cmd, fleet.ShellQuote(arg))
		}
	}
	if _, err := resolveProbePath("serve.sh", ""); err == nil {
		t.Fatal("relative path without cwd resolved")
	}
	if p, _ := resolveProbePath("$cwd/../x", "/w/sdxl"); p != "/w/x" {
		t.Fatalf("resolved %q", p)
	}
}

func TestParseSSListen(t *testing.T) {
	out := `State  Recv-Q Send-Q Local Address:Port  Peer Address:Port Process
LISTEN 0      4096       127.0.0.1:8010       0.0.0.0:*
LISTEN 0      128          0.0.0.0:22         0.0.0.0:*
LISTEN 0      4096   127.0.0.53%lo:53         0.0.0.0:*
LISTEN 0      511                *:3000             *:*
LISTEN 0      128             [::]:2222          [::]:*
LISTEN 0      128            [::1]:631           [::]:*
garbage line
`
	socks := parseSSListen(out)
	if len(socks) != 6 || socks[2].Host != "127.0.0.53" || socks[4].Host != "::" || socks[5].Port != 631 {
		t.Fatalf("socks = %+v", socks)
	}
	cases := []struct {
		port int
		addr string
		want bool
	}{
		{8010, "127.0.0.1", true}, {8010, "", true}, {8010, "10.0.0.1", false},
		{22, "127.0.0.1", true}, {3000, "::1", true}, {2222, "127.0.0.1", true},
		{631, "::1", true}, {631, "127.0.0.1", false}, {53, "127.0.0.53", true}, {9999, "", false},
	}
	for _, c := range cases {
		if _, ok := matchListen(socks, c.port, c.addr); ok != c.want {
			t.Errorf("port %d addr %q: %v", c.port, c.addr, ok)
		}
	}
}

func TestInterpretProbe(t *testing.T) {
	spec := func(s string) ProbeSpec { p, _ := ParseProbe(json.RawMessage(s)); return p }
	sha := strings.Repeat("a", 64)
	cases := []struct {
		probe  string
		raw    probeRaw
		result string
	}{
		{`{"file_exists":"/x"}`, probeRaw{RC: 0, Done: true}, ResultPass},
		{`{"file_exists":"/x"}`, probeRaw{RC: 1, Done: true}, ResultFail},
		{`{"file_exists":"/x"}`, probeRaw{Done: false}, ResultUnknown},
		{`{"file_exists":"/x"}`, probeRaw{RC: 127, Done: true}, ResultUnknown},
		{`{"file_sha256":["/x","` + sha + `"]}`, probeRaw{Out: sha + "  /x", Done: true}, ResultPass},
		{`{"file_sha256":["/x","` + sha + `"]}`, probeRaw{Out: strings.Repeat("b", 64) + "  /x", Done: true}, ResultFail},
		{`{"file_sha256":["/x","` + sha + `"]}`, probeRaw{Out: "LOOM_MISSING", Done: true}, ResultFail},
		{`{"file_sha256":"/x"}`, probeRaw{Out: "LOOM_TOO_BIG", Done: true}, ResultUnknown},
		{`{"port_listening":{"port":8010}}`, probeRaw{Out: "LISTEN 0 1 0.0.0.0:8010 0.0.0.0:*", Done: true}, ResultPass},
		{`{"port_listening":{"port":8011}}`, probeRaw{Out: "LISTEN 0 1 0.0.0.0:8010 0.0.0.0:*", Done: true}, ResultFail},
		{`{"port_listening":{"port":8010}}`, probeRaw{RC: 1, Done: true}, ResultUnknown},
		{`{"process_running":"uvicorn"}`, probeRaw{Out: "123 bash -c printf 'MK|0|begin'; pgrep -af -- 'uvicorn'", RC: 0, Done: true}, ResultFail},
		{`{"process_running":"uvicorn"}`, probeRaw{Out: "77 python -m uvicorn app:api\n123 sh -c MK pgrep", RC: 0, Done: true}, ResultPass},
		{`{"process_running":"uvicorn"}`, probeRaw{RC: 1, Done: true}, ResultFail},
		{`{"git_head":["/r","abc1234"]}`, probeRaw{Out: "abc1234def\n", Done: true}, ResultPass},
		{`{"git_head":["/r","abc1234"]}`, probeRaw{Out: "fff1234def\n", Done: true}, ResultFail},
		{`{"git_head":"/r"}`, probeRaw{Out: "fatal: not a git repository", RC: 128, Done: true}, ResultFail},
		{`{"git_clean":"/r"}`, probeRaw{Out: "", Done: true}, ResultPass},
		{`{"git_clean":"/r"}`, probeRaw{Out: " M a.go\n?? b", Done: true}, ResultFail},
		{`{"http_ok":"http://127.0.0.1:1/"}`, probeRaw{Out: "200", Done: true}, ResultPass},
		{`{"http_ok":"http://127.0.0.1:1/"}`, probeRaw{Out: "000curl: (7) Failed to connect", RC: 7, Done: true}, ResultFail},
		{`{"http_ok":"http://127.0.0.1:1/"}`, probeRaw{Out: "503curl: (22) The requested URL returned error: 503", RC: 22, Done: true}, ResultFail},
	}
	for _, c := range cases {
		if r := interpretProbe(spec(c.probe), c.raw, "MK"); r.Result != c.result {
			t.Errorf("%s %+v: %s (%s), want %s", c.probe, c.raw, r.Result, r.Reason, c.result)
		}
	}
}

// localRunner runs probe commands with the local sh, in dir.
type localRunner struct{ dir string }

func (r localRunner) Run(ctx context.Context, _ fleet.Site, cmd string) ([]byte, error) {
	c := exec.CommandContext(ctx, "sh", "-c", cmd)
	c.Dir = r.dir
	return c.Output()
}

// TestProbesRunLocally runs the real probe batch with sh against a temp dir,
// including injection attempts that must stay inert.
func TestProbesRunLocally(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "serve.sh"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	evil := []string{"a'; touch pwned1; '", "$(touch pwned2)", "`touch pwned3`", "x\" ; touch pwned4 ; \""}
	items := []probeItem{
		{Spec: ProbeSpec{Kind: ProbeFileExists, Path: "serve.sh"}, CWD: dir},
		{Spec: ProbeSpec{Kind: ProbeFileExists, Path: "$cwd/missing"}, CWD: dir},
		{Spec: ProbeSpec{Kind: ProbeFileSHA256, Path: "serve.sh", SHA: "5891b5b522d5df086d0ff0b110fbd9d21bb4fc7163af34d08286a2e846f6be03"}, CWD: dir},
		{Spec: ProbeSpec{Kind: ProbeFileExists, Path: "rel"}, CWD: ""}, // unresolvable: never runs
	}
	for _, e := range evil {
		items = append(items, probeItem{Spec: ProbeSpec{Kind: ProbeFileExists, Path: e}, CWD: dir})
		items = append(items, probeItem{Spec: ProbeSpec{Kind: ProbeGitClean, Path: e}, CWD: dir})
	}
	if _, err := exec.LookPath("pgrep"); err == nil {
		items = append(items, probeItem{Spec: ProbeSpec{Kind: ProbeProcessRunning, Pattern: "no-such-process-loom-xyz"}})
	}
	res := runProbeBatch(context.Background(), localRunner{dir}, fleet.Site{ID: "local"}, items)
	want := []string{ResultPass, ResultFail, ResultPass, ResultUnknown}
	for i, w := range want {
		if res[i].Result != w {
			t.Errorf("item %d: %s (%s), want %s", i, res[i].Result, res[i].Reason, w)
		}
	}
	if res[3].Command != "" || !strings.Contains(res[3].Reason, "cwd is unknown") {
		t.Errorf("unresolvable probe = %+v", res[3])
	}
	for i := 4; i < 4+2*len(evil); i += 2 {
		if res[i].Result != ResultFail {
			t.Errorf("evil file_exists %q: %+v", items[i].Spec.Path, res[i])
		}
	}
	if len(items) > 4+2*len(evil) {
		// The pgrep pattern appears in the probing shell's own command line;
		// that must not count as a match.
		if r := res[len(res)-1]; r.Result != ResultFail {
			t.Errorf("process_running matched itself: %+v", r)
		}
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "pwned") {
			t.Fatalf("injection ran: %s exists", e.Name())
		}
	}
}

var probeSegment = regexp.MustCompile(`printf '(LOOMPRB[0-9a-f]+)\|(\d+)\|begin\\n'; (.*?) 2>&1; printf`)

// probeRunner answers probe batches through fn and records each command.
type probeRunner struct {
	mu       sync.Mutex
	cmds     []string
	fn       func(cmd string) (string, int)
	err      error
	inflight atomic.Int32
	maxSeen  atomic.Int32
	delay    time.Duration
}

func (r *probeRunner) Run(_ context.Context, _ fleet.Site, cmd string) ([]byte, error) {
	n := r.inflight.Add(1)
	defer r.inflight.Add(-1)
	for {
		m := r.maxSeen.Load()
		if n <= m || r.maxSeen.CompareAndSwap(m, n) {
			break
		}
	}
	if r.delay > 0 {
		time.Sleep(r.delay)
	}
	r.mu.Lock()
	r.cmds = append(r.cmds, cmd)
	err := r.err
	r.mu.Unlock()
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	for _, m := range probeSegment.FindAllStringSubmatch(cmd, -1) {
		out, rc := r.fn(m[3])
		fmt.Fprintf(&b, "%s|%s|begin\n%s\n%s|%s|rc=%d\n", m[1], m[2], out, m[1], m[2], rc)
	}
	return []byte(b.String()), nil
}

func (r *probeRunner) commands() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.cmds...)
}

func fakeProbeFn(cmd string) (string, int) {
	switch {
	case strings.HasPrefix(cmd, "test -e '/w/sdxl/serve.sh'"):
		return "", 0
	case strings.HasPrefix(cmd, "test -e"):
		return "", 1
	case strings.HasPrefix(cmd, "ss -ltnH"):
		return "LISTEN 0 4096 127.0.0.1:7860 0.0.0.0:*", 0
	}
	return "", 127
}

func TestProberSchedulesBatchesAndStores(t *testing.T) {
	l := openTestLog(t)
	ctx := context.Background()
	ing, runner, st := checkerIngest(t, l)
	runner.append(checkerPath, claudeTurn(1, "/w/sdxl", "main", "write serve.sh", "ls"))
	if err := ing.ScanSite(ctx, st); err != nil {
		t.Fatal(err)
	}
	var turnID string
	_ = l.r.QueryRow(`SELECT turn_id FROM turns`).Scan(&turnID)
	// The prober's manager knows the live agent on the site.
	st.Site.Name = "bmc-40003"
	ing.mgr.States["bmc-40003"] = &st
	pr := &probeRunner{fn: fakeProbeFn}
	p := NewProber(ing.mgr, l, ProberOptions{Every: time.Hour, Tick: time.Second})
	p.runner = pr

	post, err := l.CreateContract(ctx, ContractInput{Scope: ScopeTurn, ScopeRef: turnID, Kind: KindPost, Clause: json.RawMessage(`{"probe":{"file_exists":"serve.sh"}}`)}, "human:t")
	if err != nil {
		t.Fatal(err)
	}
	inv, err := l.CreateContract(ctx, ContractInput{Scope: ScopeGlobal, Kind: KindInvariant, Clause: json.RawMessage(`{"probe":{"port_listening":{"port":8010}}}`)}, "human:t")
	if err != nil {
		t.Fatal(err)
	}
	if n := queryInt(t, l, `SELECT count(*) FROM checks WHERE contract_id = ? AND result = 'unknown'`, post.ID); n != 1 {
		t.Fatal("postcondition probe has no pending check")
	}
	if err := p.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	cmds := pr.commands()
	if len(cmds) != 1 || !strings.Contains(cmds[0], "test -e '/w/sdxl/serve.sh'") || !strings.Contains(cmds[0], "ss -ltnH") || strings.Contains(cmds[0], "tmux") {
		t.Fatalf("one batched ssh exec expected, got %q", cmds)
	}
	pc, _ := l.ListChecks(ctx, CheckQuery{ContractID: post.ID})
	if len(pc) != 1 || pc[0].Result != ResultPass || pc[0].EvidenceSeq == 0 || pc[0].Detail["path"] != "/w/sdxl/serve.sh" {
		t.Fatalf("post check = %+v", pc)
	}
	if n := queryInt(t, l, `SELECT count(*) FROM events WHERE seq = ? AND kind = 'probe'`, pc[0].EvidenceSeq); n != 1 {
		t.Fatal("evidence_seq is not the probe event")
	}
	agentID := fleet.SessionNodeID("bmc-40003", testSock, "0")
	ic, _ := l.ListChecks(ctx, CheckQuery{ContractID: inv.ID})
	if len(ic) != 1 || ic[0].Result != ResultFail || ic[0].AgentID != agentID || ic[0].TurnID != "" {
		t.Fatalf("invariant check = %+v", ic)
	}
	if n := queryInt(t, l, `SELECT count(*) FROM events WHERE kind = 'violation' AND json_extract(attrs, '$.contract_id') = ?`, inv.ID); n != 1 {
		t.Fatal("no violation event for the failed invariant probe")
	}
	// Nothing is due right after: the postcondition is settled and the
	// invariant ran within LOOM_PROBE_EVERY.
	if err := p.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if len(pr.commands()) != 1 {
		t.Fatalf("probes re-ran: %d", len(pr.commands()))
	}
	// Once due again, an unchanged result keeps its evidence and does not
	// log another violation.
	_, _ = l.w.Exec(`UPDATE checks SET checked_at = '2000-01-01T00:00:00.000000000Z' WHERE contract_id = ?`, inv.ID)
	if err := p.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	ic2, _ := l.ListChecks(ctx, CheckQuery{ContractID: inv.ID})
	if len(pr.commands()) != 2 || ic2[0].EvidenceSeq != ic[0].EvidenceSeq || queryInt(t, l, `SELECT count(*) FROM events WHERE kind = 'violation'`) != 1 {
		t.Fatalf("re-run: cmds %d, check %+v", len(pr.commands()), ic2)
	}

	// A postcondition probe that cannot run stays unknown and is retried on
	// a later pass (after the retry delay).
	post2, _ := l.CreateContract(ctx, ContractInput{Scope: ScopeTurn, ScopeRef: turnID, Kind: KindPost, Clause: json.RawMessage(`{"probe":{"git_clean":"$cwd"}}`)}, "human:t")
	pr.mu.Lock()
	pr.err = errors.New("ssh: connection reset")
	pr.mu.Unlock()
	if err := p.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	c2, _ := l.ListChecks(ctx, CheckQuery{ContractID: post2.ID})
	if c2[0].Result != ResultUnknown || c2[0].Attempts != 1 || !strings.Contains(c2[0].Reason, "ssh failed") {
		t.Fatalf("failed probe = %+v", c2[0])
	}
	pr.mu.Lock()
	pr.err = nil
	pr.mu.Unlock()
	n := len(pr.commands())
	_ = p.Pass(ctx)
	if len(pr.commands()) != n {
		t.Fatal("retried before the retry delay")
	}
	_, _ = l.w.Exec(`UPDATE checks SET checked_at = '2000-01-01T00:00:00.000000000Z' WHERE contract_id = ?`, post2.ID)
	_ = p.Pass(ctx)
	c2, _ = l.ListChecks(ctx, CheckQuery{ContractID: post2.ID})
	if len(pr.commands()) != n+1 || c2[0].Result != ResultUnknown || c2[0].Attempts != 2 {
		t.Fatalf("retry: cmds %d, check %+v", len(pr.commands())-n, c2[0])
	}
}

func TestProberSiteConcurrency(t *testing.T) {
	l := openTestLog(t)
	st := fleet.SiteState{Site: fleet.Site{ID: "s1"}, Status: "healthy"}
	m := &fleet.Manager{States: map[string]*fleet.SiteState{"s1": &st}}
	pr := &probeRunner{fn: fakeProbeFn, delay: 30 * time.Millisecond}
	p := NewProber(m, l, ProberOptions{Concurrency: 2})
	p.runner = pr
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := p.RunAdhoc(context.Background(), "", "", "s1", ProbeSpec{Kind: ProbeFileExists, Path: "/x"}, "t"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if got := pr.maxSeen.Load(); got != 2 {
		t.Fatalf("max concurrent probe commands on one site = %d, want 2", got)
	}
	if _, err := p.RunAdhoc(context.Background(), "", "", "nowhere", ProbeSpec{Kind: ProbeFileExists, Path: "/x"}, "t"); err == nil {
		t.Fatal("unknown site accepted")
	}
}

func TestProbesHTTPAndMCP(t *testing.T) {
	s, h := liveLayoutServer(t)
	s.MCP.ReadOnly = true
	pr := &probeRunner{fn: func(cmd string) (string, int) {
		if strings.HasPrefix(cmd, "ss -ltnH") {
			return "LISTEN 0 4096 0.0.0.0:7860 0.0.0.0:*", 0
		}
		return fakeProbeFn(cmd)
	}}
	s.Prober = NewProber(s.Manager, s.Events, ProberOptions{})
	s.Prober.runner = pr
	agentID := fleet.SessionNodeID("bmc-40003", liveSock, "0")

	code, body := doJSON(t, h, http.MethodPost, "/api/v1/probes", `{"agent_id":"`+agentID+`","probe":{"port_listening":{"port":7860,"addr":"127.0.0.1"}}}`)
	res, _ := body["result"].(map[string]any)
	if code != 200 || res["result"] != "pass" || res["seq"] == nil || res["agent_id"] != agentID {
		t.Fatalf("probe: %d %v", code, body)
	}
	if code, body := doJSON(t, h, http.MethodPost, "/api/v1/probes", `{"agent_id":"`+agentID+`","probe":{"http_ok":"http://203.0.113.7/"}}`); code != 400 || !strings.Contains(mustJSON(body), "loopback") {
		t.Fatalf("non-loopback: %d %v", code, body)
	}
	if code, _ := doJSON(t, h, http.MethodPost, "/api/v1/probes", `{"agent_id":"`+agentID+`","probe":{"exec":"id"}}`); code != 400 {
		t.Fatalf("unknown probe: %d", code)
	}
	// run_probe is read-only, so it is listed and works with MCP_READONLY.
	_, resp := mcpPost(t, h, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, bearer)
	if !strings.Contains(mustJSON(resp.Result), `"run_probe"`) {
		t.Fatal("run_probe hidden in read-only mode")
	}
	out := callTool(t, h, "run_probe", map[string]any{"agent_id": agentID, "probe": map[string]any{"file_exists": "$cwd/serve.sh"}})
	r := out["structuredContent"].(map[string]any)["result"].(map[string]any)
	if r["result"] != "fail" || r["path"] != "/shared_workspace_mfs/arthur/sdxl/serve.sh" {
		t.Fatalf("run_probe = %s", mustJSON(out))
	}
	for _, c := range pr.commands() {
		if strings.Contains(c, "tmux") || strings.Contains(c, "send-keys") {
			t.Fatalf("probe touched tmux: %q", c)
		}
	}
	// A contract's probe can be re-run on demand and updates its check.
	c, err := s.Events.CreateContract(context.Background(), ContractInput{Scope: ScopeAgent, ScopeRef: agentID, Kind: KindInvariant, Clause: json.RawMessage(`{"probe":{"port_listening":{"port":7860}}}`)}, "human:t")
	if err != nil {
		t.Fatal(err)
	}
	out = callTool(t, h, "run_probe", map[string]any{"contract_id": c.ID})
	if out["isError"] == true {
		t.Fatalf("run_probe contract: %s", mustJSON(out))
	}
	checks, _ := s.Events.ListChecks(context.Background(), CheckQuery{ContractID: c.ID})
	if len(checks) != 1 || checks[0].Result != ResultPass || checks[0].AgentID != agentID {
		t.Fatalf("contract probe check = %+v", checks)
	}
}

// TestProbesRunLocallyNetworkAndGit checks the real curl, ss and git
// command lines against a local HTTP server and a scratch repository.
func TestProbesRunLocallyNetworkAndGit(t *testing.T) {
	for _, bin := range []string{"curl", "ss", "git"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip(bin + " not available")
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bad" {
			w.WriteHeader(503)
		}
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())
	dir := t.TempDir()
	git := func(args ...string) string {
		c := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		out, err := c.Output()
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	_ = os.WriteFile(filepath.Join(dir, "a"), []byte("x"), 0o600)
	git("add", "a")
	git("commit", "-qm", "x")
	head := git("rev-parse", "HEAD")
	_ = os.WriteFile(filepath.Join(dir, "b"), []byte("y"), 0o600)
	items := []probeItem{
		{Spec: ProbeSpec{Kind: ProbeHTTPOK, URL: srv.URL + "/ok"}},
		{Spec: ProbeSpec{Kind: ProbeHTTPOK, URL: srv.URL + "/bad"}},
		{Spec: ProbeSpec{Kind: ProbePortListening, Port: port, Addr: "127.0.0.1"}},
		{Spec: ProbeSpec{Kind: ProbeGitHead, Path: "$cwd", SHA: head[:10]}, CWD: dir},
		{Spec: ProbeSpec{Kind: ProbeGitClean, Path: "$cwd"}, CWD: dir},
		{Spec: ProbeSpec{Kind: ProbeGitClean, Path: "/"}},
	}
	res := runProbeBatch(context.Background(), localRunner{dir}, fleet.Site{ID: "local"}, items)
	want := []string{ResultPass, ResultFail, ResultPass, ResultPass, ResultFail, ResultFail}
	for i, w := range want {
		if res[i].Result != w {
			t.Errorf("%s: %s (%s), want %s", res[i].Command, res[i].Result, res[i].Reason, w)
		}
	}
	if !strings.Contains(res[0].Reason, "200") || !strings.Contains(res[4].Reason, "1 changed") {
		t.Errorf("reasons: %q %q", res[0].Reason, res[4].Reason)
	}
	// status must not have written the index (no optional locks).
	if _, err := os.Stat(filepath.Join(dir, ".git", "index.lock")); err == nil {
		t.Error("index.lock left behind")
	}
}
