package daemon

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"runtime"
	"sync"
	"time"

	"github.com/ehsan200/em-xray/core/xray"
	"github.com/ehsan200/em-xray/internal/vpn"
)

const (
	vpnCheckEvery = 10 * time.Second
	vpnRetryMin   = 10 * time.Second
	// A server that keeps refusing (wrong password, too many sessions) may
	// lock the account if hammered.
	vpnRetryMax = 5 * time.Minute
	vpnSteady   = time.Minute // connected this long resets the retry delay
)

// States reported for a VPN.
const (
	vpnConnected  = "connected"
	vpnConnecting = "connecting"
	vpnRetrying   = "retrying"
	vpnStopped    = "stopped"
)

// vpnManager keeps the VPNs the user started connected. It leaves tunnels
// alone when the daemon stops, so an emx update doesn't drop them, and picks
// them up again on start.
type vpnManager struct {
	store   *xray.Store
	log     *log.Logger
	host    *vpn.Host
	changed func() // a tunnel came up or went down

	mu sync.Mutex
	st map[uint]*vpnState
}

type vpnState struct {
	op sync.Mutex // held while acting on or checking the tunnel

	// Guarded by vpnManager.mu.
	busy   bool
	cancel context.CancelFunc // stops the attempt in progress
	link   vpn.Link
	since  time.Time
	err    string
	fails  int
	next   time.Time
	// ours: emx connected it and it left the default route alone, so taking
	// that over later (routes can be pushed late) is a fault to act on.
	ours bool
}

func newVPNManager(store *xray.Store, dataDir string, logger *log.Logger, changed func()) *vpnManager {
	return &vpnManager{store: store, log: logger, host: vpn.NewHost(dataDir), changed: changed, st: map[uint]*vpnState{}}
}

func tunnelOf(v xray.VPN) vpn.Tunnel {
	return vpn.Tunnel{Kind: v.Kind, IPsecConn: v.IPsecConn, LAC: v.LAC, Unit: v.Unit, Config: v.Config}
}

func (m *vpnManager) state(id uint) *vpnState {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.st[id]
	if st == nil {
		st = &vpnState{}
		m.st[id] = st
	}
	return st
}

// Start checks every VPN until ctx ends, reconnecting the ones that should be
// up.
func (m *vpnManager) Start(ctx context.Context) {
	go func() {
		tk := time.NewTicker(vpnCheckEvery)
		defer tk.Stop()
		for {
			vpns, _ := m.store.ListVPNs()
			for _, v := range vpns {
				go m.check(ctx, v.Name)
			}
			select {
			case <-ctx.Done():
				return
			case <-tk.C:
			}
		}
	}()
}

// check looks at one tunnel and reconnects it if it is down and due.
func (m *vpnManager) check(ctx context.Context, name string) {
	v, err := m.store.GetVPNByName(name)
	if err != nil {
		return
	}
	st := m.state(v.ID)
	if !st.op.TryLock() {
		return // being started or stopped
	}
	defer st.op.Unlock()
	// Read again under the lock: a stop may just have finished.
	if v, err = m.store.GetVPNByName(name); err != nil {
		return
	}
	l := m.refreshLocked(ctx, *v, st)
	m.mu.Lock()
	ours, due := st.ours, !time.Now().Before(st.next)
	m.mu.Unlock()
	switch {
	case ctx.Err() != nil:
	case l.Up() && ours && m.host.TookDefaultRoute(l):
		m.log.Printf("vpn %s took over the default route — disconnecting", v.Name)
		err := errors.Join(errors.New("the VPN took over this server's default route, so it was disconnected"), m.host.Stop(ctx, tunnelOf(*v)))
		_ = m.store.SetVPNWantUp(v.ID, false)
		m.failed(st, err)
		m.refreshLocked(ctx, *v, st)
		m.changed()
	case !l.Up() && v.WantUp && due:
		_, _ = m.connectLocked(ctx, *v, st)
	}
}

// refreshLocked records whether the tunnel is up; callers hold st.op.
func (m *vpnManager) refreshLocked(ctx context.Context, v xray.VPN, st *vpnState) vpn.Link {
	l := m.host.Link(ctx, tunnelOf(v))
	if ctx.Err() != nil {
		return l // an aborted check proves nothing
	}
	m.mu.Lock()
	was := st.link
	st.link = l
	switch {
	case l.Up() && !was.Up():
		st.since, st.err = time.Now(), ""
	case !l.Up():
		st.ours = false
	case time.Since(st.since) > vpnSteady:
		st.fails = 0
	}
	m.mu.Unlock()
	if was != l {
		if l.Up() {
			if err := m.host.LooseReversePath(l.Iface); err != nil {
				m.log.Printf("vpn %s: %v", v.Name, err)
			}
			m.log.Printf("vpn %s: up on %s (%s)", v.Name, l.Iface, l.Addr)
		} else {
			m.log.Printf("vpn %s: down", v.Name)
		}
		m.changed()
	}
	return l
}

func (m *vpnManager) refreshAll(ctx context.Context) {
	vpns, _ := m.store.ListVPNs()
	for _, v := range vpns {
		st := m.state(v.ID)
		if !st.op.TryLock() {
			continue
		}
		// Not refreshLocked: at startup nothing is ready to react to a change.
		l := m.host.Link(ctx, tunnelOf(v))
		m.mu.Lock()
		if l.Up() && !st.link.Up() {
			st.since = time.Now()
		}
		st.link = l
		m.mu.Unlock()
		st.op.Unlock()
	}
}

// begin marks an attempt as running and makes it cancellable by stop.
func (m *vpnManager) begin(ctx context.Context, st *vpnState) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	m.mu.Lock()
	st.busy, st.cancel = true, cancel
	m.mu.Unlock()
	return ctx, func() {
		cancel()
		m.mu.Lock()
		st.busy, st.cancel = false, nil
		m.mu.Unlock()
	}
}

func (m *vpnManager) interrupt(st *vpnState) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if st.cancel != nil {
		st.cancel()
	}
}

// connectLocked makes one attempt; callers hold st.op.
func (m *vpnManager) connectLocked(ctx context.Context, v xray.VPN, st *vpnState) (vpn.Link, error) {
	ctx, done := m.begin(ctx, st)
	defer done()
	l, err := m.host.Start(ctx, tunnelOf(v))
	if err == nil {
		m.mu.Lock()
		st.ours = !m.host.TookDefaultRoute(l)
		m.mu.Unlock()
		m.refreshLocked(ctx, v, st)
		return l, nil
	}
	if ctx.Err() != nil {
		return l, fmt.Errorf("interrupted")
	}
	var fatal *vpn.FatalError
	if errors.As(err, &fatal) {
		// Trying again can't help; wait for the user.
		_ = m.store.SetVPNWantUp(v.ID, false)
	}
	m.failed(st, err)
	m.log.Printf("vpn %s: connect: %v", v.Name, err)
	m.refreshLocked(ctx, v, st)
	return l, err
}

func (m *vpnManager) failed(st *vpnState, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st.err = err.Error()
	st.next = time.Now().Add(min(vpnRetryMax, vpnRetryMin<<min(st.fails, 10)))
	st.fails++
}

// Control runs a user's start, stop or restart and waits for it.
func (m *vpnManager) Control(ctx context.Context, name, action string, services bool) error {
	v, err := m.store.GetVPNByName(name)
	if err != nil {
		return err
	}
	if err := vpnUsable(m.host); err != nil {
		return err
	}
	if action != "start" && action != "stop" && action != "restart" {
		return fmt.Errorf("unknown VPN action %q", action)
	}
	// Recorded first, so a background attempt can't undo a stop.
	if err := m.store.SetVPNWantUp(v.ID, action != "stop"); err != nil {
		return err
	}
	st := m.state(v.ID)
	m.interrupt(st)
	st.op.Lock()
	defer st.op.Unlock()
	t := tunnelOf(*v)

	if action != "start" {
		octx, done := m.begin(ctx, st)
		err = m.host.Stop(octx, t)
		if err == nil || services {
			// Stuck daemons are what --services is for: a failed stop
			// doesn't prevent it.
			err = nil
			if action == "restart" && services {
				err = m.host.RestartServices(octx, t)
			}
		}
		done()
		m.refreshLocked(ctx, *v, st)
		if err != nil {
			m.failed(st, err)
			return err
		}
	}
	m.mu.Lock()
	st.err, st.fails, st.next = "", 0, time.Time{}
	m.mu.Unlock()
	if action == "stop" {
		return nil
	}
	if _, err := m.connectLocked(ctx, *v, st); err != nil {
		if now, e := m.store.GetVPNByName(name); e == nil && now.WantUp {
			return fmt.Errorf("%w (still trying in the background; `emx vpn stop %s` to give up)", err, name)
		}
		return err
	}
	return nil
}

// vpnUsable says why tunnels can't be driven here, if they can't.
func vpnUsable(h *vpn.Host) error {
	if h.Root != "" {
		return nil // tests
	}
	if runtime.GOOS != "linux" {
		return fmt.Errorf("VPN control works on Linux only")
	}
	if os.Geteuid() != 0 {
		return fmt.Errorf("VPN control needs the emx daemon to run as root")
	}
	return nil
}

// Egress is the interface a vpn: target leaves by right now.
func (m *vpnManager) Egress(name string) xray.Egress {
	v, err := m.store.GetVPNByName(name)
	if err != nil {
		return xray.Egress{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.st[v.ID]
	// The address is looked up again because the tunnel itself is only
	// checked every vpnCheckEvery.
	if st == nil || !st.link.Up() || m.host.Addr(st.link.Iface) != st.link.Addr {
		return xray.Egress{}
	}
	return xray.Egress{Up: true, Iface: st.link.Iface, Source: st.link.Addr}
}

// Remove deletes a VPN and undoes emx's changes to its configuration.
func (m *vpnManager) Remove(ctx context.Context, v xray.VPN) error {
	// No longer wanted, so a background check can't start it again meanwhile.
	if err := m.store.SetVPNWantUp(v.ID, false); err != nil {
		return err
	}
	st := m.state(v.ID)
	m.interrupt(st)
	st.op.Lock()
	defer st.op.Unlock()
	if vpnUsable(m.host) == nil {
		t := tunnelOf(v)
		if t.Kind == vpn.KindOpenConnect {
			if err := m.host.Stop(ctx, t); err != nil {
				m.log.Printf("vpn %s: remove: %v", v.Name, err)
			}
		}
		if err := m.host.Release(ctx, t); err != nil {
			m.log.Printf("vpn %s: remove: %v", v.Name, err)
		}
	}
	if err := m.store.DeleteVPN(v.ID); err != nil {
		return err
	}
	m.mu.Lock()
	delete(m.st, v.ID)
	m.mu.Unlock()
	return nil
}
