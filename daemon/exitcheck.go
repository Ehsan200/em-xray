package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"golang.org/x/net/proxy"

	"github.com/ehsan200/em-xray/core/xray"
)

// Reconnecting a WireGuard exit (WARP) that stopped carrying traffic.
//
// A WireGuard outbound is one long-lived session shared by everything leaving
// through it, and nothing in xray notices when it stalls. Every pathCheckEvery
// a small download goes out through each one inside the running xray
// (xray.CheckExits). When it fails while the same download works straight from
// this box, that counts against the exit; pathStrikes in a row and the
// outbound alone is replaced live, which opens a fresh session. Connections
// through anything else are untouched. If the exit is still stuck after that,
// xray is restarted once, provided the exit ever worked (a dead entry must not
// cost everyone else their connections); from then on it only reconnects, with
// a growing cooldown, since the far end is likelier to be down.

type exitState struct {
	pathState
	failing bool
	worked  bool // seen carrying traffic since the daemon started
	actions int  // recoveries tried since it last worked
}

type exitAction int

const (
	exitNothing exitAction = iota
	exitReconnect
	exitRestart
)

// next folds one round in and says what to do about the exit.
func (e *exitState) next(v pathVerdict, pid int, now time.Time) exitAction {
	if v == pathOK {
		e.actions, e.worked = 0, true
	}
	if !e.observe(v, pid, now) {
		return exitNothing
	}
	e.actions++
	switch e.actions {
	case 1:
		// Judge the fresh session on its own rounds, without the cooldown.
		e.notBefore = time.Time{}
		return exitReconnect
	case 2:
		if e.worked {
			return exitRestart
		}
	}
	return exitReconnect
}

// CheckExits tests every WireGuard exit once and recovers the stuck ones.
func (s *Supervisor) CheckExits(ctx context.Context) {
	running, pid, _, _ := s.wd.State()
	if !running {
		return
	}
	entries, err := s.store.ListEntries()
	if err != nil {
		return
	}
	// An exit whose VPN or interface is down is blocked on purpose, not stuck.
	if entries, err = bindEntries(entries, s.egress, nil); err != nil {
		return
	}
	via := map[string]bool{}
	for _, e := range entries {
		via[e.Name] = e.Via != ""
	}
	opts := xray.ProbeOptions{URL: s.chainURL, Timeout: s.pathTimeout, MinBytes: s.chainBytes()}
	if opts.URL == "" {
		opts.URL = ChainProbeURL
	}
	if opts.Timeout == 0 {
		opts.Timeout = chainProbeTimeout
	}
	was := s.exits
	s.exits = map[string]*exitState{}
	for _, x := range xray.CheckExits(entries) {
		st := was[x.Name]
		if st == nil {
			st = &exitState{}
		}
		s.exits[x.Name] = st
		if !s.runningHas(x.Tag) {
			continue // not applied yet
		}
		v, why := s.probeExit(ctx, x, opts)
		if ctx.Err() != nil {
			return
		}
		if _, now, _, _ := s.wd.State(); now != pid {
			return // restarted meanwhile: says nothing about either process
		}
		act := st.next(v, pid, time.Now())
		if act == exitRestart && via[x.Name] {
			act = exitReconnect // its VPN may be what is broken; don't cut everyone off for it
		}
		switch {
		case v == pathOK && st.failing:
			s.log.Printf("exit check: %s works again", x.Name)
		case v == pathStuck && !st.failing:
			s.log.Printf("exit check: %s does not carry traffic (%v), though this box is online", x.Name, why)
		}
		if v != pathUnclear {
			st.failing = v == pathStuck
		}
		switch act {
		case exitReconnect:
			if err := s.reconnectOutbound(x.Tag); err != nil {
				s.log.Printf("exit check: reconnecting %s failed: %v", x.Name, err)
				return
			}
			s.log.Printf("exit check: %s stuck — reconnected it, other traffic untouched", x.Name)
		case exitRestart:
			s.log.Printf("exit check: %s still stuck after a reconnect — restarting xray%s", x.Name, procUsage(pid))
			_, _, err := s.RestartXray()
			s.healthMu.Lock()
			s.healthRestarts++
			s.healthMu.Unlock()
			if err != nil {
				s.log.Printf("exit check: restart failed: %v", err)
			}
			return
		}
	}
}

// probeExit downloads through x, and on failure straight from this box to
// tell a stuck exit from a dead uplink.
func (s *Supervisor) probeExit(ctx context.Context, x xray.CheckExit, opts xray.ProbeOptions) (pathVerdict, error) {
	var err error
	for range pathAttempts {
		if _, err = xray.ProbeSocks(ctx, xray.CheckPort, &proxy.Auth{User: x.User, Password: x.Pass}, opts); err == nil {
			return pathOK, nil
		}
	}
	if s.exitDirectURL != "" {
		opts.URL = s.exitDirectURL
	}
	if _, derr := xray.ProbeDirect(ctx, opts); derr != nil {
		return pathUnclear, err
	}
	return pathStuck, err
}

// runningOutbound returns the outbound tagged tag in the running config.
// Caller holds s.mu.
func (s *Supervisor) runningOutbound(tag string) json.RawMessage {
	var top struct {
		Outbounds []json.RawMessage `json:"outbounds"`
	}
	if s.running == nil || json.Unmarshal(s.running, &top) != nil {
		return nil
	}
	if obs := pick(top.Outbounds, []string{tag}); len(obs) == 1 {
		return obs[0]
	}
	return nil
}

func (s *Supervisor) runningHas(tag string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.runningOutbound(tag) != nil
}

// reconnectOutbound replaces one outbound of the running xray with an
// identical new one. Until it is back its traffic meets a missing outbound,
// which xray sends to the blackhole. If adding it fails, xray is restarted,
// which brings it back from the config on disk.
func (s *Supervisor) reconnectOutbound(tag string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ob := s.runningOutbound(tag)
	if ob == nil {
		return fmt.Errorf("outbound %s is not running", tag)
	}
	if err := s.apiRun("rmo", tag); err != nil {
		return err
	}
	if err := s.apiWithDoc("ado", map[string]any{"outbounds": []json.RawMessage{ob}}); err != nil {
		s.restarts.Add(1)
		s.wd.Restart()
		return fmt.Errorf("%w — restarting xray", err)
	}
	return nil
}

// probeItems is xray.ProbeOutbounds, except that entries which are WireGuard
// exits of the running xray are measured through it.
func (s *Supervisor) probeItems(ctx context.Context, items []xray.ProbeItem, opts xray.ProbeOptions) []xray.ProbeResult {
	live := map[uint]xray.CheckExit{}
	if running, _, _, _ := s.wd.State(); running {
		if entries, err := s.store.ListEntries(); err == nil {
			for _, e := range entries {
				for _, x := range xray.CheckExits([]xray.XrayEntry{e}) {
					if s.runningHas(x.Tag) {
						live[e.ID] = x
					}
				}
			}
		}
	}
	out := make([]xray.ProbeResult, len(items))
	var rest []xray.ProbeItem
	var at []int
	for i, it := range items {
		x, ok := live[it.ID]
		if it.ID == 0 || !ok {
			rest, at = append(rest, it), append(at, i)
			continue
		}
		r := xray.ProbeResult{ID: it.ID, Name: it.Name}
		if r.LatencyMs, r.Err = xray.ProbeSocks(ctx, xray.CheckPort, &proxy.Auth{User: x.User, Password: x.Pass}, opts); r.Err == nil {
			r.Passed = 1
		}
		out[i] = r
	}
	for i, r := range xray.ProbeOutbounds(ctx, rest, opts) {
		out[at[i]] = r
	}
	return out
}
