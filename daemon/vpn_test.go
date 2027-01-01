package daemon

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	emxv1 "github.com/ehsan200/em-xray/api/emxv1"
	"github.com/ehsan200/em-xray/core/xray"
	"github.com/ehsan200/em-xray/internal/vpn"
	xproxy "golang.org/x/net/proxy"
)

func fakeVPN(t *testing.T, sup *Supervisor) *vpn.Fake {
	t.Helper()
	f, stop, err := vpn.NewFake(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	sup.vpn.host = f.Host
	return f
}

func TestVPNLifecycle(t *testing.T) {
	store, sup := newTestSupervisor(t)
	f := fakeVPN(t, sup)
	srv, ctx := &Server{store: store, sup: sup}, context.Background()

	if _, err := srv.VpnAdd(ctx, &emxv1.VpnAddRequest{}); err == nil || !strings.Contains(err.Error(), "office, lab") {
		t.Errorf("ambiguous add: %v", err)
	}
	v, err := srv.VpnAdd(ctx, &emxv1.VpnAddRequest{Name: "work", From: "office"})
	if err != nil || v.Name != "work" || v.State != vpnStopped {
		t.Fatalf("%v, %v", v, err)
	}
	if c, _ := srv.VpnCandidates(ctx, nil); len(c.Candidates) != 1 {
		t.Errorf("an added VPN is still offered: %v", c)
	}
	if v, err = srv.VpnControl(ctx, &emxv1.VpnControlRequest{Name: "work", Action: "start"}); err != nil || v.State != vpnConnected || v.Iface != "ppp1" {
		t.Fatalf("start: %v, %v", v, err)
	}

	// A drop blocks the target at once, and the next check reconnects.
	if e := sup.vpn.Egress("work"); !e.Up || e.Iface != "ppp1" || e.Source != vpn.FakeL2TPIP {
		t.Errorf("egress %+v", e)
	}
	f.Drop()
	if e := sup.vpn.Egress("work"); e.Up {
		t.Errorf("egress after a drop: %+v", e)
	}
	sup.vpn.check(ctx, "work")
	if !sup.vpn.Egress("work").Up {
		t.Error("not reconnected")
	}

	// Failures back off, and a stop ends the retries.
	f.Drop()
	f.FailIPsec = true
	sup.vpn.check(ctx, "work")
	f.Calls()
	sup.vpn.check(ctx, "work")
	if calls := f.Calls(); len(calls) != 0 {
		t.Errorf("retried without waiting: %q", calls)
	}
	l, _ := srv.VpnList(ctx, nil)
	if v := l.Vpns[0]; v.State != vpnRetrying || v.Error == "" || v.RetrySec == 0 {
		t.Errorf("after a failure: %v", v)
	}
	if v, err = srv.VpnControl(ctx, &emxv1.VpnControlRequest{Name: "work", Action: "stop"}); err != nil || v.State != vpnStopped || v.WantUp || v.Error != "" {
		t.Errorf("stop: %v, %v", v, err)
	}
	f.FailIPsec = false
	f.Calls()
	sup.vpn.check(ctx, "work")
	if calls := f.Calls(); len(calls) != 0 {
		t.Errorf("a stopped VPN was started: %q", calls)
	}

	// Routes pushed late: disconnect and don't try again.
	if _, err := srv.VpnControl(ctx, &emxv1.VpnControlRequest{Name: "work", Action: "restart", Services: true}); err != nil {
		t.Fatal(err)
	}
	f.Stubborn = true
	sup.vpn.check(ctx, "work")
	l, _ = srv.VpnList(ctx, nil)
	if v := l.Vpns[0]; v.State != vpnStopped || !strings.Contains(v.Error, "default route") {
		t.Errorf("after taking the default route: %v", v)
	}
}

// Three VPNs at once, each on its own interface, each brought back on its own.
func TestThreeVPNsSideBySide(t *testing.T) {
	store, sup := newTestSupervisor(t)
	f := fakeVPN(t, sup)
	f.DefaultRoute = true
	srv, ctx := &Server{store: store, sup: sup}, context.Background()
	for _, req := range []*emxv1.VpnAddRequest{{Name: "office"}, {Name: "lab"}, {Name: "cisco", Openconnect: vpn.FakeConfig, Password: "x"}} {
		if _, err := srv.VpnAdd(ctx, req); err != nil {
			t.Fatal(err)
		}
		if v, err := srv.VpnControl(ctx, &emxv1.VpnControlRequest{Name: req.Name, Action: "start"}); err != nil || v.State != vpnConnected || v.DefaultRoute {
			t.Fatalf("%s: %v, %v", req.Name, v, err)
		}
	}
	want := map[string]xray.Egress{
		"office": {Up: true, Iface: "ppp1", Source: vpn.FakeL2TPIP},
		"lab":    {Up: true, Iface: "tun3", Source: vpn.FakeOVPNIP},
		"cisco":  {Up: true, Iface: "oc-cisco", Source: vpn.FakeOCIP},
	}
	all := func(when string) {
		t.Helper()
		for name, e := range want {
			if got := sup.vpn.Egress(name); got != e {
				t.Errorf("%s: %s leaves by %+v, want %+v", when, name, got, e)
			}
		}
	}
	all("started")
	f.Drop()
	if sup.vpn.Egress("office").Up || !sup.vpn.Egress("lab").Up || !sup.vpn.Egress("cisco").Up {
		t.Error("one VPN's drop affected another")
	}
	for name := range want {
		sup.vpn.check(ctx, name)
	}
	all("after a drop")

	backup, err := srv.ExportConfig(ctx, nil)
	if err != nil || strings.Contains(strings.ToLower(backup.Json), `"password": "x"`) {
		t.Errorf("backup: %v", err)
	}
	if _, err := srv.VpnRemove(ctx, &emxv1.VpnNameRequest{Name: "cisco"}); err != nil {
		t.Fatal(err)
	}
	if f.Read("/etc/systemd/system/emx-vpn-cisco.service") != "" || sup.vpn.Egress("cisco").Up {
		t.Error("removed VPN left something behind")
	}
}

// An entry bound to a VPN follows it and is blocked, not rerouted, while it
// is down.
func TestEntryLeavesByVPN(t *testing.T) {
	store, sup := newTestSupervisor(t)
	f := fakeVPN(t, sup)
	srv, ctx := &Server{store: store, sup: sup}, context.Background()
	if _, err := srv.VpnAdd(ctx, &emxv1.VpnAddRequest{Name: "office"}); err != nil {
		t.Fatal(err)
	}
	e := &xray.XrayEntry{Name: "fronted", Enabled: true, Outbound: `{"protocol":"vless","settings":{}}`}
	if err := store.CreateEntry(e); err != nil {
		t.Fatal(err)
	}
	e.Via = "vpn:office"
	if err := store.UpdateEntry(e); err != nil {
		t.Fatal(err)
	}
	bound := func() (string, string) {
		t.Helper()
		ents, err := store.ListEntries()
		if err != nil {
			t.Fatal(err)
		}
		egress, seen := sup.egressState(nil, ents)
		out, err := bindEntries(ents, egress, nil)
		if err != nil {
			t.Fatal(err)
		}
		if ents[0].Outbound != e.Outbound {
			t.Error("the stored outbound was changed")
		}
		return out[0].Outbound, seen
	}
	down, seenDown := bound()
	if !strings.Contains(down, "blackhole") {
		t.Errorf("VPN down: %s", down)
	}
	if _, err := srv.Test(ctx, &emxv1.TestRequest{Kind: TestKindEntry, Id: uint32(e.ID)}); err == nil {
		t.Error("tested an entry whose VPN is down by some other route")
	}
	if _, err := srv.VpnControl(ctx, &emxv1.VpnControlRequest{Name: "office", Action: "start"}); err != nil {
		t.Fatal(err)
	}
	up, seenUp := bound()
	if !strings.Contains(up, `"interface":"ppp1"`) || !strings.Contains(up, vpn.FakeL2TPIP) {
		t.Errorf("VPN up: %s", up)
	}
	if seenUp == seenDown {
		t.Error("the change wouldn't be noticed by the egress watch")
	}
	f.Drop()
	if again, _ := bound(); !strings.Contains(again, "blackhole") {
		t.Errorf("dropped: %s", again)
	}
	if _, err := srv.VpnRemove(ctx, &emxv1.VpnNameRequest{Name: "office"}); err == nil {
		t.Error("removed a VPN an entry uses")
	}
}

func TestVPNTargetChecksAndBackup(t *testing.T) {
	store, sup := newTestSupervisor(t)
	fakeVPN(t, sup)
	srv, ctx := &Server{store: store, sup: sup}, context.Background()
	if _, err := srv.checkTarget("vpn:office"); err == nil {
		t.Error("unknown VPN accepted as a target")
	}
	if _, err := srv.VpnAdd(ctx, &emxv1.VpnAddRequest{Name: "office"}); err != nil {
		t.Fatal(err)
	}
	if got, err := srv.checkTarget("vpn:office"); err != nil || got != "vpn:office" {
		t.Errorf("%q, %v", got, err)
	}
	in := &xray.Inbound{Name: "gate", Enabled: true, Protocol: "socks", Listen: "127.0.0.1", Port: 1, Target: "vpn:office"}
	if err := store.CreateInbound(in); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.VpnRemove(ctx, &emxv1.VpnNameRequest{Name: "office"}); err == nil {
		t.Error("removed a VPN an inbound uses")
	}
	if err := store.DeleteInbound(in.ID); err != nil {
		t.Fatal(err)
	}
	backup, err := srv.ExportConfig(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.VpnRemove(ctx, &emxv1.VpnNameRequest{Name: "office"}); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.ImportConfig(ctx, &emxv1.ImportRequest{Json: backup.Json}); err != nil {
		t.Fatal(err)
	}
	if v, err := store.GetVPNByName("office"); err != nil || v.LAC != "office-l2tp" || v.WantUp {
		t.Errorf("restored %+v, %v", v, err)
	}
	bad := strings.Replace(backup.Json, `"office-l2tp"`, `"x\nc y"`, 1)
	if _, err := srv.ImportConfig(ctx, &emxv1.ImportRequest{Json: bad}); err == nil {
		t.Error("imported a VPN with a newline in its name")
	}
}

// Against the real xray: a vpn: inbound works while the tunnel is up, and once
// it drops nothing gets out, although the destination is reachable from this
// box directly. The same goes for the moments before the config catches up.
func TestVPNTargetFailsClosedOnRealXray(t *testing.T) {
	needRealXray(t)
	useFreeXrayPorts(t)
	lo, _ := ifaceNames(t)
	store, sup := newRealSupervisor(t)
	echo := startEcho(t)
	if err := store.CreateVPN(&xray.VPN{Name: "office", Kind: vpn.KindOpenVPN, Unit: "x.service"}); err != nil {
		t.Fatal(err)
	}
	v, _ := store.GetVPNByName("office")
	addr := "127.0.0.1"
	sup.vpn.host = &vpn.Host{Root: t.TempDir(), Addr: func(string) string { return addr }}
	link := func(iface, a string) {
		addr = a
		st := sup.vpn.state(v.ID)
		sup.vpn.mu.Lock()
		st.link = vpn.Link{Iface: iface, Addr: a}
		sup.vpn.mu.Unlock()
		sup.reconcileEgress()
	}
	link(lo, "127.0.0.1")
	gate := freePort(t)
	if err := store.CreateInbound(&xray.Inbound{Name: "gate", Enabled: true, Protocol: "socks", Listen: "127.0.0.1", Port: gate, Target: "vpn:office"}); err != nil {
		t.Fatal(err)
	}
	if err := sup.Reconcile(); err != nil {
		t.Fatal(err)
	}
	waitListening(t, gate)
	if err := sup.waitAPIReady(10 * time.Second); err != nil {
		t.Fatal(err)
	}
	passes := func() bool {
		d, err := xproxy.SOCKS5("tcp", "127.0.0.1:"+strconv.Itoa(gate), nil, xproxy.Direct)
		if err != nil {
			t.Fatal(err)
		}
		c, err := d.Dial("tcp", echo)
		if err != nil {
			return false
		}
		defer c.Close()
		return tryRoundTrip(c, "hello") == nil
	}
	if !passes() {
		t.Fatal("no traffic while the VPN is up")
	}
	_, pid, _, _ := sup.XrayState()

	link("", "")
	if passes() {
		t.Error("traffic got out while the VPN was down")
	}
	// The interface and its address are gone, but the config still names them.
	link("gone0", "203.0.113.9")
	if passes() {
		t.Error("traffic got out by the default route when the interface vanished")
	}
	link(lo, "127.0.0.1")
	if !passes() {
		t.Error("no traffic after the VPN came back")
	}
	if _, now, _, _ := sup.XrayState(); now != pid {
		t.Errorf("xray restarted (pid %d → %d); changes must apply live", pid, now)
	}
}
