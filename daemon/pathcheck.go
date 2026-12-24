package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ehsan200/em-xray/core/xray"
	"github.com/ehsan200/em-xray/internal/xraybin"
)

// Restarting an xray that answers its api but no longer carries traffic.
//
// The health monitor (checkXrayHealth) only asks the api whether the process
// responds, so an xray whose data path is stuck looks healthy forever and
// someone has to restart it by hand. This check sends a real download into
// the live process: a throwaway xray plays the master and dials its server
// through the live slot inbound, so the live routing, balancer and member
// outbounds all have to work.
//
// A failure there is usually a bad node or uplink, which a restart does not
// fix and which costs every open connection. So a failure only counts against
// xray when the same master, in the same round, works through every node the
// live balancer may have used, dialled directly, and no master at all gets
// through the live process. pathStrikes such rounds without a success in
// between restart xray; if that doesn't help, the next restart waits
// pathCooldownMin, doubling up to pathCooldownMax.
//
// Data costs: a healthy round is one small download, masters taking turns.
//
// WireGuard masters are left out: a second session on the same key takes the
// peer's replies away from the live one.

const (
	pathCheckEvery  = 2 * time.Minute
	pathStrikes     = 3
	pathAttempts    = 2
	pathCooldownMin = 30 * time.Minute
	pathCooldownMax = 6 * time.Hour
)

type pathVerdict int

const (
	pathUnclear pathVerdict = iota // failing, but nodes or uplink may be why
	pathOK
	pathStuck
)

// pathState decides when stuck rounds add up to a restart. Only the check
// loop uses it.
type pathState struct {
	pid       int // the process the strikes are against
	strikes   int
	turn      int // which master the next round tries first
	notBefore time.Time
	cooldown  time.Duration
}

// observe folds one round on process pid in and reports whether to restart.
func (p *pathState) observe(v pathVerdict, pid int, now time.Time) bool {
	if pid != p.pid {
		p.pid, p.strikes = pid, 0
	}
	switch v {
	case pathOK:
		p.strikes, p.cooldown, p.notBefore = 0, 0, time.Time{}
	case pathStuck:
		p.strikes++
	}
	if v != pathStuck || p.strikes < pathStrikes || now.Before(p.notBefore) {
		return false
	}
	p.strikes = 0
	p.cooldown = min(max(p.cooldown*2, pathCooldownMin), pathCooldownMax)
	p.notBefore = now.Add(p.cooldown)
	return true
}

// pathTarget is one master as the live process currently routes it.
type pathTarget struct {
	master   string
	outbound string // the master's own outbound
	live     string // outbound JSON dialling the live slot inbound as master
	active   []xray.SlotMember
}

// pathTargets lists the masters to test. Those not ranked yet are skipped:
// which node the live balancer used would be unknown.
func pathTargets(slots []xray.Slot, entries []xray.XrayEntry) []pathTarget {
	outbounds := map[string]string{}
	for _, e := range entries {
		if !e.Enabled || !e.IsMaster() || xray.IsWireGuard(e.Outbound) {
			continue
		}
		ob, err := xray.MasterProbeOutbound(e)
		if err != nil {
			continue
		}
		outbounds[e.Name] = ob
	}
	var out []pathTarget
	for _, sl := range slots {
		byKey := map[string]xray.SlotMember{}
		for _, m := range sl.Members {
			byKey[m.Key] = m
		}
		for _, master := range sl.SlotMasters() {
			ob, ok := outbounds[master]
			if !ok {
				continue
			}
			t := pathTarget{master: master, outbound: ob, live: xray.SlotDialerOutbound(sl.Index, master)}
			pick := sl.PickOf(master)
			for _, k := range pick.Picked[:pick.ActiveCount()] {
				if m, ok := byKey[k]; ok {
					t.active = append(t.active, m)
				}
			}
			if len(t.active) > 0 {
				out = append(out, t)
			}
		}
	}
	return out
}

// judgePath turns a full round into a verdict. live and direct are by target;
// direct[i][j] is target i through its j-th active node.
func judgePath(live []bool, direct [][]bool) pathVerdict {
	for _, ok := range live {
		if ok {
			return pathOK
		}
	}
	for _, nodes := range direct {
		all := len(nodes) > 0
		for _, ok := range nodes {
			all = all && ok
		}
		if all {
			return pathStuck
		}
	}
	return pathUnclear
}

// StartPathCheck checks the live data path in the background.
func (s *Supervisor) StartPathCheck(ctx context.Context) {
	go func() {
		tk := time.NewTicker(pathCheckEvery)
		defer tk.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tk.C:
				s.CheckPath(ctx)
				s.CheckExits(ctx)
			}
		}
	}()
}

// CheckPath runs one round and restarts xray when it has proven stuck.
func (s *Supervisor) CheckPath(ctx context.Context) {
	running, pid, _, _ := s.wd.State()
	if !running {
		return
	}
	v, ok := s.probePath(ctx)
	if !ok || ctx.Err() != nil {
		return
	}
	// A restart during the round makes its result say nothing about either
	// process.
	if _, now, _, _ := s.wd.State(); now != pid {
		return
	}
	restart := s.path.observe(v, pid, time.Now())
	if v == pathStuck {
		s.log.Printf("path check: no master gets through the running xray, yet its nodes work when dialled directly (strike %d)", max(s.path.strikes, 1))
	}
	if !restart {
		return
	}
	s.log.Printf("path check: xray is stuck — restarting it%s", procUsage(pid))
	_, _, err := s.RestartXray()
	s.healthMu.Lock()
	s.healthRestarts++
	s.healthMu.Unlock()
	if err != nil {
		s.log.Printf("path check: restart failed: %v", err)
	}
}

// probePath tests the live path; ok is false when there was nothing to test
// or the test itself couldn't run.
func (s *Supervisor) probePath(ctx context.Context) (v pathVerdict, ok bool) {
	entries, err := s.store.ListEntries()
	if err != nil {
		return 0, false
	}
	targets := pathTargets(s.loadedSlotsSnapshot(), entries)
	if len(targets) == 0 {
		return 0, false
	}
	bin, err := xraybin.Extract(s.paths.Cache)
	if err != nil {
		s.log.Printf("path check: %v", err)
		return 0, false
	}
	opts := xray.ProbeOptions{
		Bin: bin, AssetDir: s.paths.AssetDir(), WorkDir: s.paths.Runtime,
		URL: s.chainURL, Timeout: s.pathTimeout, Attempts: 1, MinBytes: s.chainBytes(),
	}
	if opts.URL == "" {
		opts.URL = ChainProbeURL
	}
	if opts.Timeout == 0 {
		opts.Timeout = chainProbeTimeout
	}

	first := targets[s.path.turn%len(targets)]
	s.path.turn++
	res := xray.ProbeOutbounds(ctx, []xray.ProbeItem{{Name: first.master, Outbound: first.outbound, Via: first.live}}, opts)
	if res[0].Passed > 0 {
		return pathOK, true
	}

	// That one failed: every master through the live process, and each
	// directly through the nodes the live balancer has for it.
	var items []xray.ProbeItem
	for _, t := range targets {
		items = append(items, xray.ProbeItem{Name: t.master, Outbound: t.outbound, Via: t.live})
		for _, m := range t.active {
			items = append(items, xray.ProbeItem{Name: t.master, Outbound: t.outbound, Via: m.Outbound})
		}
	}
	opts.Attempts = pathAttempts
	res = xray.ProbeOutbounds(ctx, items, opts)
	live, direct := make([]bool, len(targets)), make([][]bool, len(targets))
	i := 0
	for t := range targets {
		live[t] = res[i].Passed > 0
		i++
		for range targets[t].active {
			direct[t] = append(direct[t], res[i].Passed > 0)
			i++
		}
	}
	return judgePath(live, direct), true
}

// procUsage describes pid's memory, threads and open files for the log, so a
// restart leaves a trace of what had built up. "" where /proc is missing.
func procUsage(pid int) string {
	dir := filepath.Join("/proc", strconv.Itoa(pid))
	status, err := os.ReadFile(filepath.Join(dir, "status"))
	if err != nil {
		return ""
	}
	var parts []string
	for _, line := range strings.Split(string(status), "\n") {
		if k, v, ok := strings.Cut(line, ":"); ok && (k == "VmRSS" || k == "VmSwap" || k == "Threads") {
			parts = append(parts, k+" "+strings.Join(strings.Fields(v), " "))
		}
	}
	if fds, err := os.ReadDir(filepath.Join(dir, "fd")); err == nil {
		parts = append(parts, fmt.Sprintf("open files %d", len(fds)))
	}
	return " (" + strings.Join(parts, ", ") + ")"
}
