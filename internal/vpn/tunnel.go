package vpn

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Link is a tunnel's network interface; the zero Link means it is down.
type Link struct {
	Iface string
	Addr  string // its IPv4 address
}

// Up reports whether the tunnel has a usable interface.
func (l Link) Up() bool { return l.Iface != "" && l.Addr != "" }

// FatalError is a failure that trying again can't fix.
type FatalError struct{ msg string }

func (e *FatalError) Error() string { return e.msg }

func fatalf(format string, a ...any) error { return &FatalError{fmt.Sprintf(format, a...)} }

// publicProbes are looked up (never contacted) to see where ordinary traffic
// leaves. One in each half of the address space: OpenVPN's redirect-gateway
// def1 takes the default route over as two /1 routes.
var publicProbes = []string{"1.1.1.1", "193.0.14.129"}

// TookDefaultRoute reports whether the box's own traffic leaves by the tunnel.
func (h *Host) TookDefaultRoute(l Link) bool {
	return l.Up() && slices.ContainsFunc(publicProbes, func(p string) bool { return h.Source(p) == l.Addr })
}

// Link returns the tunnel's interface if the tunnel is up.
func (h *Host) Link(ctx context.Context, t Tunnel) Link {
	var iface string
	switch t.Kind {
	case KindL2TP:
		lac, ok := h.lac(t.LAC)
		// A ppp link whose IPsec is gone runs in the clear, if at all: it
		// counts as down.
		if !ok || !h.saUp(ctx, t.IPsecConn) {
			return Link{}
		}
		iface = h.pppIface(lac)
	case KindOpenVPN, KindOpenConnect:
		active, pid := h.unitState(ctx, t.Unit)
		if !active {
			return Link{}
		}
		if iface = h.tunIface(pid); iface == "" && t.Kind == KindOpenVPN {
			iface = h.openvpnDev(t.Unit)
		}
	}
	if iface == "" {
		return Link{}
	}
	if addr := h.Addr(iface); addr != "" {
		return Link{iface, addr}
	}
	return Link{}
}

// Start brings the tunnel up, without routes of its own, and waits for its
// interface. One that takes over the box's default route all the same is taken
// down again: that would cut off SSH and move every other connection into the
// VPN. One that is already up that way is reconnected without the route.
func (h *Host) Start(ctx context.Context, t Tunnel) (Link, error) {
	if err := t.Validate(); err != nil {
		return Link{}, fatalf("%v", err)
	}
	l := h.Link(ctx, t)
	if l.Up() && !h.TookDefaultRoute(l) {
		return l, nil
	}
	if err := h.isolate(ctx, t); err != nil {
		return Link{}, err
	}
	if l.Up() {
		if err := h.Stop(ctx, t); err != nil {
			return Link{}, err
		}
	}
	var err error
	peer := ""
	if t.Kind == KindL2TP {
		lac, ok := h.lac(t.LAC)
		if !ok {
			return Link{}, fatalf("no [lac %s] in %s", t.LAC, xl2tpdConf)
		}
		peer = lnsHost(lac)
		l, err = h.startL2TP(ctx, t, lac)
	} else {
		l, err = h.startUnit(ctx, t)
	}
	if err != nil {
		return Link{}, err
	}
	if err := sleep(ctx, h.Settle); err != nil {
		return Link{}, err
	}
	if h.TookDefaultRoute(l) {
		return Link{}, errors.Join(fatalf("the VPN took over this server's default route, so it was disconnected; %s", noDefaultHint(t)), h.Stop(ctx, t))
	}
	if peer != "" && h.Source(peer) == l.Addr {
		return Link{}, errors.Join(fatalf("the VPN routes its own server (%s) into itself, so it was disconnected; add a host route for that address through the normal gateway", peer), h.Stop(ctx, t))
	}
	return l, nil
}

func noDefaultHint(t Tunnel) string {
	if t.Kind == KindL2TP {
		return "look for what adds it in /etc/ppp/ip-up.d"
	}
	return "look for what adds it in the scripts its config runs"
}

func (h *Host) startL2TP(ctx context.Context, t Tunnel, lac map[string]string) (Link, error) {
	swan, err := h.strongswanUnit(ctx)
	if err != nil {
		return Link{}, err
	}
	if active, _ := h.unitState(ctx, swan); !active {
		if _, err := h.run(ctx, startTimeout, "systemctl", "start", swan); err != nil {
			return Link{}, err
		}
	}
	// IPsec first: L2TP dialed without it would go out unencrypted.
	dialerUp, _ := h.unitState(ctx, "xl2tpd.service")
	if !h.saUp(ctx, t.IPsecConn) {
		if dialerUp {
			_ = h.lacCommand("d " + t.LAC)
		}
		// A daemon that just started answers before it has loaded its
		// connections.
		for wait := 0; ; wait++ {
			if err = h.connLoaded(ctx, t.IPsecConn); err == nil || wait == 20 {
				break
			}
			if err := sleep(ctx, 500*time.Millisecond); err != nil {
				return Link{}, err
			}
		}
		if err != nil {
			return Link{}, err
		}
		if _, err := h.run(ctx, startTimeout, "ipsec", "up", t.IPsecConn); err != nil {
			return Link{}, err
		}
		if !h.saUp(ctx, t.IPsecConn) {
			return Link{}, fmt.Errorf("IPsec connection %s did not come up", t.IPsecConn)
		}
	}

	dialing := false
	if !dialerUp {
		if _, err := h.run(ctx, startTimeout, "systemctl", "start", "xl2tpd.service"); err != nil {
			return Link{}, err
		}
		dialing = strings.EqualFold(lac["autodial"], "yes")
	}
	if !dialing {
		// A call left over from an earlier attempt makes xl2tpd ignore the
		// connect, so hang up first.
		for _, c := range []string{"d ", "c "} {
			if err := h.lacCommandRetry(ctx, c+t.LAC); err != nil {
				return Link{}, err
			}
			if err := sleep(ctx, time.Second); err != nil {
				return Link{}, err
			}
		}
	}
	l, err := h.waitLink(ctx, t)
	if err != nil {
		return l, fmt.Errorf("IPsec is up but L2TP got no address: %w; see: journalctl -t pppd -t xl2tpd -n 50", err)
	}
	return l, nil
}

// lacCommandRetry allows a just-started xl2tpd a few seconds to open its pipe.
func (h *Host) lacCommandRetry(ctx context.Context, cmd string) error {
	for i := 0; ; i++ {
		err := h.lacCommand(cmd)
		if err == nil || i == 10 {
			return err
		}
		if err := sleep(ctx, 500*time.Millisecond); err != nil {
			return err
		}
	}
}

func (h *Host) startUnit(ctx context.Context, t Tunnel) (Link, error) {
	if _, err := h.run(ctx, startTimeout, "systemctl", "start", t.Unit); err != nil {
		return Link{}, err
	}
	l, err := h.waitLink(ctx, t)
	if errors.Is(err, errUnitStopped) {
		return l, h.unitFailure(ctx, t)
	}
	if err != nil {
		return l, fmt.Errorf("%s is running but has no address: %w; see: journalctl -u %s -n 50", t.Unit, err, t.Unit)
	}
	return l, nil
}

// errUnitStopped: the tunnel's service gave up while it was waited for.
var errUnitStopped = errors.New("service stopped")

func (h *Host) waitLink(ctx context.Context, t Tunnel) (Link, error) {
	deadline := time.Now().Add(linkTimeout)
	for {
		if l := h.Link(ctx, t); l.Up() {
			return l, nil
		}
		if t.Unit != "" {
			if active, _ := h.unitState(ctx, t.Unit); !active {
				return Link{}, errUnitStopped
			}
		}
		if time.Now().After(deadline) {
			return Link{}, fmt.Errorf("nothing after %s", linkTimeout)
		}
		if err := sleep(ctx, 500*time.Millisecond); err != nil {
			return Link{}, err
		}
	}
}

// Stop takes the tunnel down. For L2TP the daemons keep running: other tunnels
// may use them.
func (h *Host) Stop(ctx context.Context, t Tunnel) error {
	if err := t.Validate(); err != nil {
		return err
	}
	if t.Unit != "" {
		_, err := h.run(ctx, startTimeout, "systemctl", "stop", t.Unit)
		return err
	}
	if lac, ok := h.lac(t.LAC); ok && h.lacCommand("d "+t.LAC) == nil {
		// Let the hangup travel inside IPsec before that goes away.
		for i := 0; i < 10 && h.pppIface(lac) != ""; i++ {
			if err := sleep(ctx, 500*time.Millisecond); err != nil {
				return err
			}
		}
	}
	if !h.saUp(ctx, t.IPsecConn) {
		return nil
	}
	_, err := h.run(ctx, startTimeout, "ipsec", "down", t.IPsecConn)
	return err
}

// RestartServices restarts the daemons behind a tunnel, for when they are
// stuck. Every other tunnel on the same daemons drops too.
func (h *Host) RestartServices(ctx context.Context, t Tunnel) error {
	units := []string{t.Unit}
	if t.Kind == KindL2TP {
		swan, err := h.strongswanUnit(ctx)
		if err != nil {
			return err
		}
		// xl2tpd may dial as soon as it starts (autodial), so it stays
		// stopped until Start has IPsec up.
		if _, err := h.run(ctx, startTimeout, "systemctl", "stop", "xl2tpd.service"); err != nil {
			return err
		}
		units = []string{swan}
	}
	for _, u := range units {
		if _, err := h.run(ctx, startTimeout, "systemctl", "restart", u); err != nil {
			return err
		}
	}
	return nil
}

// connLoaded checks that strongSwan runs and knows a connection, which
// statusall lists as `NAME:  local...remote  IKEv1`.
func (h *Host) connLoaded(ctx context.Context, conn string) error {
	out, err := h.run(ctx, queryTimeout, "ipsec", "statusall")
	if err != nil {
		return err
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), conn+":") {
			return nil
		}
	}
	return fmt.Errorf("strongSwan has not loaded connection %s", conn)
}

// saUp reports whether an IPsec connection has an installed tunnel. strongSwan
// prints it as `NAME{1}:  INSTALLED, TRANSPORT, …`.
func (h *Host) saUp(ctx context.Context, conn string) bool {
	out, err := h.run(ctx, queryTimeout, "ipsec", "status", conn)
	if err != nil {
		return false
	}
	for _, line := range strings.Split(out, "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), conn+"{"); ok && strings.Contains(rest, "INSTALLED") {
			return true
		}
	}
	return false
}

func (h *Host) unitState(ctx context.Context, unit string) (active bool, pid string) {
	out, _ := h.run(ctx, queryTimeout, "systemctl", "show", "-p", "ActiveState", "-p", "MainPID", unit)
	for _, line := range strings.Split(out, "\n") {
		switch k, v, _ := strings.Cut(strings.TrimSpace(line), "="); k {
		case "ActiveState":
			active = v == "active"
		case "MainPID":
			pid = v
		}
	}
	return active, pid
}

// strongswanUnit returns the unit that runs strongSwan's ipsec daemon, which
// distributions name differently.
func (h *Host) strongswanUnit(ctx context.Context) (string, error) {
	for _, u := range []string{"strongswan-starter.service", "strongswan.service", "ipsec.service"} {
		out, _ := h.run(ctx, queryTimeout, "systemctl", "show", "-p", "LoadState", u)
		if strings.Contains(out, "LoadState=loaded") {
			return u, nil
		}
	}
	return "", fatalf("no strongSwan service found on this box")
}
