package daemon

import (
	"context"
	"fmt"
	"net"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/ehsan200/em-xray/core/xray"
)

// Inbounds with an iface: or vpn: target, and entries with such a Via, leave by
// a network interface that can disappear at any time. xray doesn't treat a failed interface bind as an
// error: it logs it and dials by the default route, exposing this box's own
// address. So the generated config says what each interface looks like right
// now, blocks targets whose interface is missing, and is regenerated whenever
// that changes.

const egressWatchEvery = 2 * time.Second

// egress looks up where an iface: or vpn: name leads right now.
func (s *Supervisor) egress(kind, name string) xray.Egress {
	if kind == xray.KindVPN {
		return s.vpn.Egress(name)
	}
	return ifaceEgress(name)
}

// bindEntries returns the entries with each one's Via and fake SNI worked into
// its outbound. Without relays fake SNIs are left out.
func bindEntries(entries []xray.XrayEntry, egress func(kind, name string) xray.Egress, relays *spoofRelays) ([]xray.XrayEntry, error) {
	out := slices.Clone(entries)
	for i := range out {
		e := &out[i]
		if !e.Enabled && (relays == nil || !relays.temp) {
			continue
		}
		ob, up, err := bindEntry(relayKey(*e), *e, egress, relays)
		if err != nil {
			return nil, fmt.Errorf("entry %q: %w", e.Name, err)
		}
		if e.Outbound = ob; !up {
			e.Mux = false // nothing to multiplex in a blackhole
		}
	}
	return out, nil
}

// bindEntry is bindEntries for one; up is false when its way out is missing,
// and the outbound then a blackhole. A master is left as it is: its pool's
// nodes dial its server.
func bindEntry(key string, e xray.XrayEntry, egress func(kind, name string) xray.Egress, relays *spoofRelays) (ob string, up bool, err error) {
	if e.IsMaster() {
		return e.Outbound, true, nil
	}
	to := xray.Egress{Up: true}
	if e.Via != "" {
		kind, name, err := xray.ParseTarget(e.Via)
		if err != nil {
			return "", false, err
		}
		to = egress(kind, name)
	}
	switch {
	case to.Up && e.Spoof != "" && relays != nil:
		ob, err = relays.outbound(key, e, to)
	case e.Via != "":
		ob, err = xray.BindOutbound(e.Outbound, to)
	default:
		ob = e.Outbound
	}
	return ob, to.Up, err
}

// egressState looks up every interface the enabled inbounds and entries use. The
// string identifies the result, to tell when it changed.
func (s *Supervisor) egressState(inbounds []xray.Inbound, entries []xray.XrayEntry) (func(kind, name string) xray.Egress, string) {
	found := map[string]xray.Egress{}
	look := func(target string) {
		if kind, name, err := xray.ParseTarget(target); err == nil && (kind == xray.KindIface || kind == xray.KindVPN) {
			found[kind+":"+name] = s.egress(kind, name)
		}
	}
	for _, in := range inbounds {
		if in.Enabled {
			look(in.Target)
		}
	}
	for _, e := range entries {
		if e.Enabled {
			look(e.Via)
			look(e.Reverse)
		}
	}
	var id []string
	for k, e := range found {
		if e.Up {
			k += "=" + e.Iface + "/" + e.Source
		}
		id = append(id, k)
	}
	slices.Sort(id)
	return func(kind, name string) xray.Egress { return found[kind+":"+name] }, strings.Join(id, " ")
}

// ifaceEgress describes a plain network interface. The source address is fixed
// only when there is exactly one to choose: with several (or IPv6 next to
// IPv4) the kernel's own choice per destination is the right one. Linux only:
// macOS lets a socket with a fixed source reach loopback whatever interface it
// is bound to.
func ifaceEgress(name string) xray.Egress {
	ifc, err := net.InterfaceByName(name)
	if err != nil || ifc.Flags&net.FlagUp == 0 {
		return xray.Egress{}
	}
	e := xray.Egress{Up: true, Iface: name}
	addrs, _ := ifc.Addrs()
	var usable []string
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && !n.IP.IsLinkLocalUnicast() {
			usable = append(usable, n.IP.String())
		}
	}
	if runtime.GOOS == "linux" && len(usable) == 1 && net.ParseIP(usable[0]).To4() != nil {
		e.Source = usable[0]
	}
	return e
}

// StartEgressWatch regenerates the config when an interface in use appears,
// disappears or changes address.
func (s *Supervisor) StartEgressWatch(ctx context.Context) {
	go func() {
		tk := time.NewTicker(egressWatchEvery)
		defer tk.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tk.C:
				s.reconcileEgress()
			}
		}
	}()
}

// reconcileEgress applies interface changes since the last generated config.
func (s *Supervisor) reconcileEgress() {
	inbounds, err := s.store.ListInbounds()
	if err != nil {
		return
	}
	entries, err := s.store.ListEntries()
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, now := s.egressState(inbounds, entries)
	if now == s.egressSeen {
		return
	}
	s.log.Printf("egress interfaces changed: %s", now)
	if err := s.reconcileLocked(); err != nil {
		s.log.Printf("egress change: reconcile: %v", err)
		s.egressSeen = now // don't retry every tick
	}
}
