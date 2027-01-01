package vpn

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
)

var l2tp = Tunnel{Kind: KindL2TP, IPsecConn: "office", LAC: "office-l2tp"}
var ovpn = Tunnel{Kind: KindOpenVPN, Unit: fakeOVPN}

func newFake(t *testing.T) *Fake {
	t.Helper()
	f, stop, err := NewFake(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	return f
}

func TestCandidates(t *testing.T) {
	got := newFake(t).Candidates(context.Background())
	if len(got) != 2 || got[0].Name != "office" || got[0].Tunnel != l2tp || got[1].Name != "lab" || got[1].Tunnel != ovpn {
		t.Fatalf("got %+v", got)
	}
}

func TestL2TPStartStop(t *testing.T) {
	f, ctx := newFake(t), context.Background()
	if l := f.Link(ctx, l2tp); l.Up() {
		t.Fatalf("up before start: %v", l)
	}
	l, err := f.Start(ctx, l2tp)
	if err != nil || l != (Link{"ppp1", FakeL2TPIP}) {
		t.Fatalf("%v, %v; want ppp1, not the unrelated ppp0", l, err)
	}
	calls := f.Calls()
	// Dialing before IPsec is up would send L2TP in the clear.
	if up, dial := slices.Index(calls, "ipsec up office"), slices.Index(calls, "xl2tpd c office-l2tp"); up < 0 || dial < up {
		t.Errorf("order: %q", calls)
	}
	if _, err := f.Start(ctx, l2tp); err != nil || len(f.Calls()) != 0 {
		t.Errorf("starting a running tunnel: %v", err)
	}
	if err := f.Stop(ctx, l2tp); err != nil || f.Link(ctx, l2tp).Up() {
		t.Fatalf("stop: %v", err)
	}
	if calls := f.Calls(); !slices.Equal(calls, []string{"xl2tpd d office-l2tp", "ipsec down office"}) {
		t.Errorf("stop ran %q", calls)
	}
}

func TestL2TPRestartServices(t *testing.T) {
	f, ctx := newFake(t), context.Background()
	if err := f.RestartServices(ctx, l2tp); err != nil {
		t.Fatal(err)
	}
	if l, err := f.Start(ctx, l2tp); err != nil || !l.Up() {
		t.Fatalf("%v, %v", l, err)
	}
	want := []string{"systemctl stop xl2tpd.service", "systemctl restart strongswan-starter.service", "ipsec up office", "systemctl start xl2tpd.service"}
	got := slices.DeleteFunc(f.Calls(), func(c string) bool { return strings.HasPrefix(c, "xl2tpd d") })
	if !slices.Equal(got, want) {
		t.Errorf("ran %q\nwant %q", got, want)
	}
}

// A ppp link that outlives its IPsec must not count as up.
func TestL2TPWithoutIPsecIsDown(t *testing.T) {
	f, ctx := newFake(t), context.Background()
	if _, err := f.Start(ctx, l2tp); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.sa = false
	f.mu.Unlock()
	if l := f.Link(ctx, l2tp); l.Up() {
		t.Fatalf("up without IPsec: %v", l)
	}
}

func TestStartFailures(t *testing.T) {
	ctx := context.Background()
	fatal := func(err error) bool { var f *FatalError; return errors.As(err, &f) }

	f := newFake(t)
	f.FailIPsec = true
	if _, err := f.Start(ctx, l2tp); err == nil || fatal(err) || !strings.Contains(err.Error(), "establishing connection 'office' failed") {
		t.Errorf("ipsec failure: %v", err)
	}
	for _, tun := range []Tunnel{l2tp, ovpn} {
		f = newFake(t)
		f.Stubborn = true
		if _, err := f.Start(ctx, tun); !fatal(err) || f.Link(ctx, tun).Up() {
			t.Errorf("%s took the default route: %v, up=%v", tun.Kind, err, f.Link(ctx, tun).Up())
		}
	}
	f = newFake(t)
	f.BadPassword = true
	if _, err := f.Start(ctx, OpenConnect("cisco", FakeConfig)); !fatal(err) || !strings.Contains(err.Error(), "emx vpn password") {
		t.Errorf("refused login: %v; retrying it could lock the account", err)
	}
	if _, err := f.Start(ctx, Tunnel{Kind: KindL2TP, IPsecConn: "office", LAC: "gone"}); !fatal(err) {
		t.Errorf("missing lac: %v", err)
	}
	for _, bad := range []Tunnel{{Kind: KindL2TP, IPsecConn: "a b", LAC: "x"}, {Kind: KindL2TP, IPsecConn: "a", LAC: "x\nc y"}, {Kind: KindOpenVPN, Unit: "--now"},
		{Kind: KindOpenConnect, Unit: "sshd.service", Config: "/root/x"}, {Kind: KindOpenConnect, Unit: "emx-vpn-a.service", Config: "/root/x\"\nUser=x"},
		{Kind: "ssh"}} {
		if bad.Validate() == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

func TestOpenVPN(t *testing.T) {
	f, ctx := newFake(t), context.Background()
	if l, err := f.Start(ctx, ovpn); err != nil || l != (Link{"tun3", FakeOVPNIP}) {
		t.Fatalf("%v, %v", l, err)
	}
	if err := f.Stop(ctx, ovpn); err != nil || f.Link(ctx, ovpn).Up() {
		t.Fatalf("stop: %v", err)
	}
}

func TestPPPMatching(t *testing.T) {
	f := newFake(t)
	lac, _ := f.lac("office-l2tp")
	pppd := func(n, args string) {
		t.Helper()
		if err := f.write("/proc/9"+n+"/cmdline", strings.ReplaceAll("/usr/sbin/pppd plugin pppol2tp.so pppol2tp 7 "+args, " ", "\x00")); err != nil {
			t.Fatal(err)
		}
		if err := f.write("/run/ppp"+n+".pid", "9"+n+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	pppd("5", "file "+fakePPPopts+" ipparam 192.0.2.77")
	if got := f.pppIface(lac); got != "" {
		t.Errorf("matched %s, which goes to another server", got)
	}
	pppd("6", "file "+fakePPPopts+" ipparam "+FakeServer)
	if got := f.pppIface(lac); got != "ppp6" {
		t.Errorf("got %q, want ppp6", got)
	}
	pppd("7", "file "+fakePPPopts)
	if got := f.pppIface(lac); got != "" {
		t.Errorf("picked %s out of two possible links", got)
	}
}

// VPNs that want the default route don't get it, what emx changed to ensure
// that is put back on release, and the files keep their mode.
func TestKeepsDefaultRoute(t *testing.T) {
	ctx := context.Background()
	f := newFake(t)
	f.DefaultRoute = true
	opts := "noauth\npassword x\nreplacedefaultroute\ndefaultroute" // no final newline
	if err := os.WriteFile(f.path(fakePPPopts), []byte(opts), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(f.path(fakePPPopts), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tun := range []Tunnel{l2tp, ovpn, OpenConnect("cisco", FakeConfig)} {
		for range 2 { // the second time nothing is left to change
			l, err := f.Start(ctx, tun)
			if err != nil || !l.Up() || f.TookDefaultRoute(l) {
				t.Fatalf("%s: %v, %v", tun.Kind, l, err)
			}
			if err := f.Stop(ctx, tun); err != nil {
				t.Fatal(err)
			}
		}
	}
	if got := f.read(fakePPPopts); got != opts+"\n"+pppLine+"\n" {
		t.Errorf("options file: %q", got)
	}
	if st, _ := os.Stat(f.path(fakePPPopts)); st.Mode().Perm() != 0o600 {
		t.Errorf("options file mode %v", st.Mode())
	}
	if got := f.read(dropIn(fakeOVPN)); !strings.Contains(got, "ExecStart=\nExecStart=/usr/sbin/openvpn --suppress-timestamps --nobind --config lab.conf --route-noexec\n") {
		t.Errorf("drop-in: %q", got)
	}
	for _, tun := range []Tunnel{l2tp, ovpn} {
		if err := f.Release(ctx, tun); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.read(fakePPPopts); got != opts+"\n" {
		t.Errorf("released options file: %q", got)
	}
	if got := f.read(dropIn(fakeOVPN)); got != "" {
		t.Errorf("drop-in left behind: %q", got)
	}
}

// One already connected with the default route is reconnected without it.
func TestStartFreesDefaultRoute(t *testing.T) {
	ctx, f := context.Background(), newFake(t)
	f.DefaultRoute = true
	if _, err := f.run(ctx, "systemctl", "start", fakeOVPN); err != nil {
		t.Fatal(err)
	}
	if l := f.Link(ctx, ovpn); !f.TookDefaultRoute(l) {
		t.Fatal("setup: the route isn't taken")
	}
	if l, err := f.Start(ctx, ovpn); err != nil || f.TookDefaultRoute(l) {
		t.Fatalf("%v, %v", l, err)
	}
}

func TestOpenVPNServerIsLeftAlone(t *testing.T) {
	f := newFake(t)
	if err := f.write("/etc/openvpn/client/lab.conf", "dev tun\nserver 10.8.0.0 255.255.255.0\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Start(context.Background(), ovpn); err != nil || f.read(dropIn(fakeOVPN)) != "" {
		t.Fatalf("%v; drop-in %q", err, f.read(dropIn(fakeOVPN)))
	}
}

func TestOpenConnectUnit(t *testing.T) {
	ctx, f := context.Background(), newFake(t)
	tun := OpenConnect("cisco", FakeConfig)
	if err := f.SetPassword(tun, "two\nlines"); err == nil {
		t.Error("accepted a password with a newline")
	}
	if err := f.SetPassword(tun, "s3cret"); err != nil {
		t.Fatal(err)
	}
	pw := f.passwordFile(tun)
	if st, err := os.Stat(f.path(pw)); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("password file: %v, %v", st, err)
	}
	if l, err := f.Start(ctx, tun); err != nil || l != (Link{"oc-cisco", FakeOCIP}) {
		t.Fatalf("%v, %v", l, err)
	}
	unit := f.read(unitDir + "/" + tun.Unit)
	for _, want := range []string{
		`ExecStart=/usr/sbin/openconnect "--config=/root/vpn.config" "--script=/bin/sh /var/lib/emx/vpn/iface-only.sh" --interface=oc-cisco --non-inter --passwd-on-stdin` + "\n",
		"StandardInput=file:" + pw + "\n", "Type=simple\n",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("unit lacks %q:\n%s", want, unit)
		}
	}
	if strings.Contains(unit, "s3cret") {
		t.Error("the password is in the unit file, which everyone can read")
	}
	if err := f.Release(ctx, tun); err != nil || f.read(unitDir+"/"+tun.Unit) != "" || f.read(pw) != "" {
		t.Errorf("release: %v", err)
	}
	long, other := OpenConnect("a-very-long-vpn-name-1", "/x"), OpenConnect("a-very-long-vpn-name-2", "/x")
	if len(long.ifaceName()) > 15 || long.ifaceName() == other.ifaceName() {
		t.Errorf("interface names %q, %q", long.ifaceName(), other.ifaceName())
	}
	if OpenConnect("a b", "/x").Unit == OpenConnect("a-b", "/x").Unit {
		t.Error("two names share a unit")
	}
}

func TestLooseReversePath(t *testing.T) {
	for _, tc := range []struct{ all, own, want string }{{"0", "0", "0"}, {"1", "0", "2"}, {"0", "1", "2"}, {"2", "1", "1"}} {
		f := newFake(t)
		for p, v := range map[string]string{"all": tc.all, "ppp1": tc.own} {
			if err := f.write("/proc/sys/net/ipv4/conf/"+p+"/rp_filter", v); err != nil {
				t.Fatal(err)
			}
		}
		if err := f.LooseReversePath("ppp1"); err != nil {
			t.Fatal(err)
		}
		if got := f.read("/proc/sys/net/ipv4/conf/ppp1/rp_filter"); got != tc.want {
			t.Errorf("all=%s own=%s: %s, want %s", tc.all, tc.own, got, tc.want)
		}
	}
}
