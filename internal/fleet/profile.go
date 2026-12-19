package fleet

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// profileScript reads one resource sample of a node and of each agent's
// process tree. It is read-only and needs nothing beyond python3.
const profileScript = `import json,os,sys
args=json.loads(sys.argv[1])
def rd(p):
    try:
        with open(p) as f:
            return f.read()
    except Exception:
        return ""
o={"uptime":float((rd("/proc/uptime") or "0").split()[0]),"ncpu":os.cpu_count() or 0,"hz":os.sysconf("SC_CLK_TCK")}
for l in rd("/proc/stat").splitlines():
    f=l.split()
    if f[0]=="cpu":
        v=[int(x) for x in f[1:9]]
        o["cpu_total"]=sum(v)
        o["cpu_busy"]=sum(v)-v[3]-v[4]
    elif f[0]=="btime":
        o["btime"]=int(f[1])
m={}
for l in rd("/proc/meminfo").splitlines():
    f=l.split()
    m[f[0][:-1]]=int(f[1])*1024
for k,n in (("mem_total","MemTotal"),("mem_available","MemAvailable"),("swap_total","SwapTotal"),("swap_free","SwapFree")):
    o[k]=m.get(n,0)
o["load1"]=float((rd("/proc/loadavg") or "0").split()[0])
for r in ("cpu","memory","io"):
    for l in rd("/proc/pressure/"+r).splitlines():
        f=l.split()
        if f[0]=="some":
            o["psi_"+r]=float(dict(x.split("=") for x in f[1:])["avg60"])
ifs={}
for l in rd("/proc/net/dev").splitlines()[2:]:
    n,_,v=l.partition(":")
    v=v.split()
    n=n.strip()
    if n!="lo":
        ifs[n]=(int(v[0]),int(v[8]))
# Physical interfaces only when there are any, so bridged and tunneled
# traffic is not counted twice.
use=[n for n in ifs if os.path.exists("/sys/class/net/"+n+"/device")] or list(ifs)
o["net_rx"]=sum(ifs[n][0] for n in use)
o["net_tx"]=sum(ifs[n][1] for n in use)
dr=dw=0
for l in rd("/proc/diskstats").splitlines():
    f=l.split()
    n=f[2]
    if os.path.exists("/sys/block/"+n) and not n.startswith(("loop","ram","dm-","md","zram")):
        dr+=int(f[5])*512
        dw+=int(f[9])*512
o["disk_read"]=dr
o["disk_write"]=dw
# Only local filesystems: statvfs on a hung network mount would block.
local=("ext2","ext3","ext4","xfs","btrfs","zfs","f2fs")
mounts=[]
seen=set()
for l in rd("/proc/mounts").splitlines():
    dev,path,fs=l.split()[:3]
    path=path.replace("\\040"," ")
    if not (fs in local or (path=="/" and fs=="overlay") or (path in ("/tmp","/dev/shm") and fs=="tmpfs")):
        continue
    key=path if fs=="tmpfs" else dev
    if key in seen or len(mounts)>=32:
        continue
    seen.add(key)
    try:
        s=os.statvfs(path)
    except Exception:
        continue
    if s.f_blocks:
        mounts.append({"path":path,"total":s.f_blocks*s.f_frsize,"used":(s.f_blocks-s.f_bfree)*s.f_frsize,"avail":s.f_bavail*s.f_frsize,"inodes":s.f_files,"inodes_free":s.f_favail})
o["mounts"]=mounts
kids={}
stat={}
for d in os.listdir("/proc"):
    if not d.isdigit():
        continue
    s=rd("/proc/"+d+"/stat")
    f=s[s.rfind(")")+2:].split()
    if len(f)<22:
        continue
    stat[int(d)]=f
    kids.setdefault(int(f[1]),[]).append(int(d))
page=os.sysconf("SC_PAGE_SIZE")
agents=[]
for a in args["agents"]:
    todo=list(a["pids"])
    done=set()
    g={"agent_id":a["agent_id"],"procs":0,"rss":0,"cpu_ticks":0,"write_bytes":0}
    while todo:
        pid=todo.pop()
        if pid in done or pid not in stat:
            continue
        done.add(pid)
        todo.extend(kids.get(pid,[]))
        f=stat[pid]
        g["procs"]+=1
        g["rss"]+=int(f[21])*page
        # includes reaped children, so short-lived commands are counted
        g["cpu_ticks"]+=sum(int(x) for x in f[11:15])
        for l in rd("/proc/%d/io"%pid).splitlines():
            if l.startswith("write_bytes:"):
                g["write_bytes"]+=int(l.split()[1])
    agents.append(g)
o["agents"]=agents
print(json.dumps(o))
`

const profileTimeout = 30 * time.Second

// Mount is the usage of one local filesystem.
type Mount struct {
	Path       string `json:"path"`
	Total      int64  `json:"total"`
	Used       int64  `json:"used"`
	Avail      int64  `json:"avail"`
	Inodes     int64  `json:"inodes"`
	InodesFree int64  `json:"inodes_free"`
}

// UsedPct matches df: blocks reserved for root count as unavailable.
func (m Mount) UsedPct() float64 {
	if m.Used+m.Avail <= 0 {
		return 0
	}
	return 100 * float64(m.Used) / float64(m.Used+m.Avail)
}

// HostSample is one reading of a node. Rates are averages since the previous
// sample and are absent on the first one and after a reboot.
type HostSample struct {
	Uptime       float64 `json:"uptime"`
	BootTime     int64   `json:"btime"`
	NCPU         int     `json:"ncpu"`
	HZ           int     `json:"hz"`
	CPUTotal     int64   `json:"cpu_total"`
	CPUBusy      int64   `json:"cpu_busy"`
	Load1        float64 `json:"load1"`
	MemTotal     int64   `json:"mem_total"`
	MemAvailable int64   `json:"mem_available"`
	SwapTotal    int64   `json:"swap_total"`
	SwapFree     int64   `json:"swap_free"`
	PSICPU       float64 `json:"psi_cpu"`
	PSIMemory    float64 `json:"psi_memory"`
	PSIIO        float64 `json:"psi_io"`
	NetRx        int64   `json:"net_rx"`
	NetTx        int64   `json:"net_tx"`
	DiskRead     int64   `json:"disk_read"`
	DiskWrite    int64   `json:"disk_write"`
	Mounts       []Mount `json:"mounts"`

	CPUPct       *float64 `json:"cpu_pct,omitempty"`
	NetRxBps     *float64 `json:"net_rx_bps,omitempty"`
	NetTxBps     *float64 `json:"net_tx_bps,omitempty"`
	DiskReadBps  *float64 `json:"disk_read_bps,omitempty"`
	DiskWriteBps *float64 `json:"disk_write_bps,omitempty"`
}

// MemUsedPct is the share of memory that is not available.
func (h HostSample) MemUsedPct() float64 {
	if h.MemTotal <= 0 {
		return 0
	}
	return 100 * float64(h.MemTotal-h.MemAvailable) / float64(h.MemTotal)
}

// Fullest returns the mount with the highest usage.
func (h HostSample) Fullest() (Mount, bool) {
	var out Mount
	for _, m := range h.Mounts {
		if out.Path == "" || m.UsedPct() > out.UsedPct() {
			out = m
		}
	}
	return out, out.Path != ""
}

// AgentSample sums one agent's process tree. It does not include containers,
// which are children of the container daemon, and shared memory is counted
// once per process.
type AgentSample struct {
	AgentID    string `json:"agent_id"`
	PaneID     string `json:"pane_id,omitempty"`
	Procs      int    `json:"procs"`
	RSS        int64  `json:"rss"`
	CPUTicks   int64  `json:"cpu_ticks"`
	WriteBytes int64  `json:"write_bytes"`

	// CPUPct is in percent of one core.
	CPUPct   *float64 `json:"cpu_pct,omitempty"`
	WriteBps *float64 `json:"write_bps,omitempty"`
}

// Sample is one health check of a site. Error is set, and the readings are
// empty, when the node could be scanned but not sampled.
type Sample struct {
	SiteID string        `json:"site_id"`
	TS     time.Time     `json:"ts"`
	Error  string        `json:"error,omitempty"`
	Host   HostSample    `json:"host"`
	Agents []AgentSample `json:"agents"`
}

type profileTarget struct {
	AgentID string `json:"agent_id"`
	PaneID  string `json:"-"`
	PIDs    []int  `json:"pids"`
}

func profileTargets(siteID string, panes []Pane) []profileTarget {
	targets := []profileTarget{}
	index := map[string]int{}
	for _, p := range panes {
		if p.Agent == "" || p.PanePID <= 0 {
			continue
		}
		id := SessionNodeID(siteID, p.Socket, p.SessionName)
		i, ok := index[id]
		if !ok {
			i, index[id] = len(targets), len(targets)
			targets = append(targets, profileTarget{AgentID: id, PaneID: p.PaneID})
		}
		targets[i].PIDs = append(targets[i].PIDs, p.PanePID)
	}
	return targets
}

// Profile takes one sample of a site.
func Profile(ctx context.Context, runner CommandRunner, site Site, panes []Pane) (Sample, error) {
	targets := profileTargets(site.ID, panes)
	arg, err := json.Marshal(map[string]any{"agents": targets})
	if err != nil {
		return Sample{}, err
	}
	out, err := runner.Run(ctx, site, "python3 -I -c "+ShellQuote(profileScript)+" "+ShellQuote(string(arg)))
	if err != nil {
		return Sample{}, err
	}
	var raw struct {
		HostSample
		Agents []AgentSample `json:"agents"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(out))), &raw); err != nil {
		return Sample{}, fmt.Errorf("parse sample: %w", err)
	}
	for i := range raw.Agents {
		for _, t := range targets {
			if t.AgentID == raw.Agents[i].AgentID {
				raw.Agents[i].PaneID = t.PaneID
			}
		}
	}
	return Sample{SiteID: site.ID, TS: time.Now().UTC(), Host: raw.HostSample, Agents: raw.Agents}, nil
}

func rate(prev, next int64, seconds float64) *float64 {
	if next < prev || seconds <= 0 {
		return nil
	}
	v := float64(next-prev) / seconds
	return &v
}

// addRates derives averages from two samples of the same boot.
func addRates(prev, next *Sample) {
	p, n := prev.Host, &next.Host
	// Elapsed time comes from the node's monotonic uptime, not a wall clock.
	seconds := n.Uptime - p.Uptime
	if p.BootTime != n.BootTime || seconds <= 0 {
		return
	}
	if total := n.CPUTotal - p.CPUTotal; total > 0 && n.CPUBusy >= p.CPUBusy {
		v := 100 * float64(n.CPUBusy-p.CPUBusy) / float64(total)
		n.CPUPct = &v
	}
	n.NetRxBps, n.NetTxBps = rate(p.NetRx, n.NetRx, seconds), rate(p.NetTx, n.NetTx, seconds)
	n.DiskReadBps, n.DiskWriteBps = rate(p.DiskRead, n.DiskRead, seconds), rate(p.DiskWrite, n.DiskWrite, seconds)
	before := map[string]AgentSample{}
	for _, a := range prev.Agents {
		before[a.AgentID] = a
	}
	for i := range next.Agents {
		a := &next.Agents[i]
		old, ok := before[a.AgentID]
		if !ok {
			continue
		}
		if v := rate(old.CPUTicks, a.CPUTicks, seconds); v != nil && n.HZ > 0 {
			pct := 100 * *v / float64(n.HZ)
			a.CPUPct = &pct
		}
		a.WriteBps = rate(old.WriteBytes, a.WriteBytes, seconds)
	}
}

// profileIfDue samples a site whose last sample is older than the profile
// interval. It is part of the health check loop.
func (m *Manager) profileIfDue(ctx context.Context, siteID string) {
	if m.onSample == nil || m.profileInterval <= 0 {
		return
	}
	now := time.Now()
	m.mu.Lock()
	state, ok := m.States[siteID]
	// Half a scan of slack keeps the cadence from drifting by one scan.
	if !ok || state.Status != "healthy" || now.Sub(state.profiledAt) < m.profileInterval-m.ScanInterval/2 {
		m.mu.Unlock()
		return
	}
	state.profiledAt = now
	site, panes := state.Site, append([]Pane(nil), state.Discovery.Panes...)
	m.mu.Unlock()
	runCtx, cancel := context.WithTimeout(ctx, profileTimeout)
	defer cancel()
	sample, err := Profile(runCtx, m.Runner, site, panes)
	if ctx.Err() != nil {
		return // shutting down
	}
	if err != nil {
		m.onSample(Sample{SiteID: siteID, TS: time.Now().UTC(), Error: err.Error()})
		return
	}
	m.mu.Lock()
	if state.lastSample != nil {
		addRates(state.lastSample, &sample)
	}
	state.lastSample = &sample
	m.mu.Unlock()
	m.onSample(sample)
}
