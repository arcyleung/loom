package trajectory

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"loom/internal/fleet"
	"strconv"
)

// Transcript discovery and tailing run as one read-only python3 script per
// site per scan. It maps each agent pane to its transcript and prints new
// bytes of every tracked transcript:
//
//	<marker>MAP\t{json mapResult}\n
//	<marker>FILE\t{json fileHeader}\n<len raw bytes>\n
//
// The script only reads: /proc, ~/.claude/sessions/<pid>.json, transcripts,
// ~/.codex/thread-writer-locks and ~/.codex/state_5.sqlite opened with
// mode=ro. It never writes files on the site and never touches tmux.
const ingestScript = `import glob, json, os, re, sqlite3, sys, urllib.parse
a = json.loads(sys.argv[1])
M = a["marker"].encode()
cap = int(a["cap"])
H = os.path.expanduser("~")
out = sys.stdout.buffer
def rd(p):
    try:
        with open(p, "rb") as f:
            return f.read()
    except Exception:
        return None
procs = {}
kids = {}
for d in os.listdir("/proc"):
    if not d.isdigit():
        continue
    s = rd("/proc/" + d + "/stat")
    if not s:
        continue
    s = s.decode("utf-8", "replace")
    r = s.rfind(")")
    f = s[r + 2:].split()
    if len(f) < 20:
        continue
    pid = int(d)
    procs[pid] = (int(f[1]), s[s.find("(") + 1:r], f[19])
    kids.setdefault(int(f[1]), []).append(pid)
btime = 0
for line in (rd("/proc/stat") or b"").decode().splitlines():
    if line.startswith("btime "):
        btime = int(line.split()[1])
try:
    hz = os.sysconf("SC_CLK_TCK")
except Exception:
    hz = 100
def env(pid):
    e = rd("/proc/%d/environ" % pid)
    if e is None:
        return None
    o = {}
    for kv in e.split(b"\0"):
        k, _, v = kv.partition(b"=")
        o[k.decode("utf-8", "replace")] = v.decode("utf-8", "replace")
    return o
def emit(kind, obj, body=None):
    out.write(M + kind.encode() + b"\t" + json.dumps(obj).encode() + b"\n")
    if body is not None:
        out.write(body + b"\n")
def cwd_of(pid):
    try:
        return os.readlink("/proc/%d/cwd" % pid)
    except Exception:
        return ""
# grok lists its live sessions by pid and process start time.
def grok_session(res, pids):
    if not pids:
        return
    try:
        live = json.loads(rd(H + "/.grok/active_sessions.json") or b"[]")
    except Exception:
        return
    for pid in pids:
        mine = [j for j in live if isinstance(j, dict) and j.get("pid") == pid and str(j.get("pid_start")) == procs[pid][2] and re.fullmatch(r"[0-9a-fA-F-]{8,64}", str(j.get("session_id") or ""))]
        if not mine:
            continue
        j = max(mine, key=lambda j: str(j.get("opened_at") or ""))
        sid = j["session_id"]
        cwd = str(j.get("cwd") or "")
        d = H + "/.grok/sessions/" + urllib.parse.quote(cwd, safe="") + "/" + sid
        if not os.path.isdir(d):
            g = glob.glob(H + "/.grok/sessions/*/" + sid)
            d = g[0] if g else ""
        if d and os.path.exists(d + "/updates.jsonl"):
            try:
                title = str(json.loads(rd(d + "/summary.json") or b"{}").get("session_summary") or "")[:300]
            except Exception:
                title = ""
            res.update(status="exact", agent="grok", pid=pid, path=d + "/updates.jsonl", session_id=sid, cwd=cwd, title=title)
            return
# agy (Antigravity) holds its conversation's lock or database file open.
def agy_session(res, pids):
    for pid in pids:
        ids = {"presence": set(), "conversations": set()}
        try:
            fds = os.listdir("/proc/%d/fd" % pid)
        except Exception:
            continue
        root = ""
        for fd in fds:
            try:
                t = os.readlink("/proc/%d/fd/%s" % (pid, fd))
            except Exception:
                continue
            m = re.match(r"(.*/antigravity-cli)/(presence|conversations)/([0-9a-fA-F-]{36})\.(?:lock|db)$", t)
            if m:
                root = m.group(1)
                ids[m.group(2)].add(m.group(3))
        found = ids["presence"] or ids["conversations"]
        paths = []
        for i in sorted(found):
            d = root + "/brain/" + i + "/.system_generated/logs/"
            for name in ("transcript_full.jsonl", "transcript.jsonl"):
                if os.path.exists(d + name):
                    paths.append((i, d + name))
                    break
        if len(paths) == 1:
            res.update(status="exact", agent="agy", pid=pid, path=paths[0][1], session_id=paths[0][0], cwd=cwd_of(pid))
            return
        if len(paths) > 1:
            res.update(status="ambiguous", agent="agy", pid=pid, candidates=[p for _, p in paths])
            return
maps = []
codex = []
for p in a["panes"]:
    res = {"i": p["i"], "status": "none", "candidates": []}
    seen = set()
    todo = [p["pane_pid"]]
    found = []
    while todo and len(seen) < 512:
        pid = todo.pop(0)
        if pid in seen or pid not in procs:
            continue
        seen.add(pid)
        if procs[pid][1] in ("claude", "codex", "grok", "agy"):
            found.append(pid)
        todo.extend(kids.get(pid, []))
    agents = []
    for pid in found:
        e = env(pid)
        if not e or e.get("TMUX_PANE") != p["pane_id"]:
            continue
        t = e.get("TMUX", "").split(",")
        if len(t) < 2 or t[0] != p["socket"] or (p["server_pid"] and t[1] != str(p["server_pid"])):
            continue
        agents.append(pid)
    for pid in agents:
        if procs[pid][1] != "claude":
            continue
        try:
            j = json.loads(rd(H + "/.claude/sessions/%d.json" % pid) or b"null")
        except Exception:
            j = None
        if not isinstance(j, dict) or str(j.get("procStart")) != procs[pid][2] or not j.get("sessionId"):
            continue
        sid = str(j["sessionId"])
        cwd = str(j.get("cwd") or "")
        path = H + "/.claude/projects/" + re.sub(r"[^A-Za-z0-9]", "-", cwd) + "/" + sid + ".jsonl"
        if not os.path.exists(path):
            g = glob.glob(H + "/.claude/projects/*/" + glob.escape(sid) + ".jsonl")
            path = g[0] if g else ""
        if path:
            res.update(status="exact", agent="claude", pid=pid, path=path, session_id=sid)
            break
    if res["status"] == "none":
        grok_session(res, [pid for pid in agents if procs[pid][1] == "grok"])
    if res["status"] == "none":
        agy_session(res, [pid for pid in agents if procs[pid][1] == "agy"])
    cx = [pid for pid in agents if procs[pid][1] == "codex"]
    if res["status"] == "none" and cx:
        start = min(btime + int(procs[pid][2]) / hz for pid in cx)
        try:
            cwd = os.readlink("/proc/%d/cwd" % cx[-1])
        except Exception:
            cwd = p.get("cwd", "")
        res.update(agent="codex", pid=cx[-1])
        codex.append((res, cwd, start))
    maps.append(res)
if codex:
    try:
        locks = [os.path.basename(x)[:-5] for x in glob.glob(H + "/.codex/thread-writer-locks/*.lock")]
        rows = []
        if locks:
            db = sqlite3.connect("file:" + H + "/.codex/state_5.sqlite?mode=ro", uri=True, timeout=2)
            try:
                rows = db.execute("SELECT id, rollout_path, cwd, updated_at, coalesce(title,''), coalesce(first_user_message,''), coalesce(git_sha,''), coalesce(git_branch,'') FROM threads WHERE id IN (%s)" % ",".join("?" * len(locks)), locks).fetchall()
            finally:
                db.close()
        for res, cwd, start in codex:
            m = [r for r in rows if r[2] == cwd and (r[3] or 0) >= start - 2]
            res["candidates"] = [r[1] for r in m]
            if len(m) == 1:
                r = m[0]
                res.update(status="exact", path=r[1], session_id=r[0], title=r[4][:300], first_user_message=r[5][:300], git_sha=r[6], git_branch=r[7])
            elif len(m) > 1:
                res["status"] = "ambiguous"
    except Exception as ex:
        for res, cwd, start in codex:
            res.update(status="error", error=str(ex)[:300])
for res in maps:
    emit("MAP", res)
files = dict(a["files"])
for res in maps:
    if res["status"] == "exact" and res["path"] not in files:
        files[res["path"]] = {"offset": 0, "inode": 0}
for path, k in files.items():
    h = {"path": path}
    try:
        st = os.stat(path)
        h.update(size=st.st_size, inode=st.st_ino)
        off = int(k["offset"])
        if st.st_ino != int(k["inode"]) and int(k["inode"]) != 0 or st.st_size < off:
            off = 0
        n = max(0, min(st.st_size - off, cap))
        with open(path, "rb") as f:
            f.seek(off)
            body = f.read(n)
        h.update(start=off, len=len(body))
        emit("FILE", h, body)
    except Exception as ex:
        h["error"] = str(ex)[:300]
        emit("FILE", h)
out.flush()
`

// ingestPane is one agent pane sent to the remote script.
type ingestPane struct {
	I         int    `json:"i"`
	Socket    string `json:"socket"`
	ServerPID int    `json:"server_pid"`
	PaneID    string `json:"pane_id"`
	PanePID   int    `json:"pane_pid"`
	CWD       string `json:"cwd"`
}

// ingestFile is a tracked transcript and where its next read starts.
type ingestFile struct {
	Offset int64  `json:"offset"`
	Inode  uint64 `json:"inode"`
}

type ingestRequest struct {
	Marker string                `json:"marker"`
	Cap    int64                 `json:"cap"`
	Panes  []ingestPane          `json:"panes"`
	Files  map[string]ingestFile `json:"files"`
}

// mapResult is the pane → transcript mapping the script found.
type mapResult struct {
	I                int      `json:"i"`
	Status           string   `json:"status"` // exact | ambiguous | none | error
	Agent            string   `json:"agent,omitempty"`
	PID              int      `json:"pid,omitempty"`
	Path             string   `json:"path,omitempty"`
	SessionID        string   `json:"session_id,omitempty"`
	CWD              string   `json:"cwd,omitempty"`
	Title            string   `json:"title,omitempty"`
	FirstUserMessage string   `json:"first_user_message,omitempty"`
	GitSHA           string   `json:"git_sha,omitempty"`
	GitBranch        string   `json:"git_branch,omitempty"`
	Candidates       []string `json:"candidates,omitempty"`
	Error            string   `json:"error,omitempty"`
}

// fileChunk is up to cap bytes of one transcript starting at Start.
type fileChunk struct {
	Path  string `json:"path"`
	Size  int64  `json:"size"`
	Inode uint64 `json:"inode"`
	Start int64  `json:"start"`
	Len   int    `json:"len"`
	Error string `json:"error,omitempty"`
	Data  []byte `json:"-"`
}

func newIngestMarker() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "LOOMING" + hex.EncodeToString(b)
}

func ingestCommand(req ingestRequest) (string, error) {
	if req.Files == nil {
		req.Files = map[string]ingestFile{}
	}
	if req.Panes == nil {
		req.Panes = []ingestPane{}
	}
	b, err := json.Marshal(req)
	if err != nil {
		return "", err
	}
	return "python3 -I -c " + fleet.ShellQuote(ingestScript) + " " + fleet.ShellQuote(string(b)), nil
}

// parseIngestOutput splits the script output into mapping results and file
// chunks. Anything before the first marker (e.g. login-shell noise) is
// ignored. File bodies are length-framed, so transcript bytes can never be
// mistaken for a record.
func parseIngestOutput(out []byte, marker string) ([]mapResult, []fileChunk, error) {
	var maps []mapResult
	var files []fileChunk
	m := []byte(marker)
	pos := 0
	for {
		i := bytes.Index(out[pos:], m)
		if i < 0 {
			break
		}
		pos += i + len(m)
		nl := bytes.IndexByte(out[pos:], '\n')
		if nl < 0 {
			return maps, files, fmt.Errorf("truncated ingest record")
		}
		line := out[pos : pos+nl]
		pos += nl + 1
		kind, payload, _ := bytes.Cut(line, []byte("\t"))
		switch string(kind) {
		case "MAP":
			var r mapResult
			if err := json.Unmarshal(payload, &r); err != nil {
				return maps, files, fmt.Errorf("invalid MAP record: %w", err)
			}
			maps = append(maps, r)
		case "FILE":
			var c fileChunk
			if err := json.Unmarshal(payload, &c); err != nil {
				return maps, files, fmt.Errorf("invalid FILE record: %w", err)
			}
			if c.Error == "" {
				if c.Len < 0 || pos+c.Len > len(out) {
					return maps, files, fmt.Errorf("truncated FILE body for %s", strconv.Quote(c.Path))
				}
				c.Data = out[pos : pos+c.Len]
				pos += c.Len
				if pos < len(out) && out[pos] == '\n' {
					pos++
				}
			}
			files = append(files, c)
		default:
			// Not one of ours (the marker is random, so this is only noise).
		}
	}
	return maps, files, nil
}
