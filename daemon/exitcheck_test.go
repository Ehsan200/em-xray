package daemon

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	emxv1 "github.com/ehsan200/em-xray/api/emxv1"
	"github.com/ehsan200/em-xray/core/xray"
	"github.com/ehsan200/em-xray/internal/xraybin"
)

func TestExitStateEscalates(t *testing.T) {
	now := time.Now()
	stuck := func(e *exitState) (act exitAction) {
		for range pathStrikes {
			if a := e.next(pathStuck, 1, now); a != exitNothing {
				act = a
			}
		}
		return act
	}
	e := &exitState{}
	e.next(pathOK, 1, now)
	if got := stuck(e); got != exitReconnect {
		t.Fatalf("first: %v, want reconnect", got)
	}
	if got := stuck(e); got != exitRestart {
		t.Fatalf("still stuck after a reconnect: %v, want restart", got)
	}
	if got := stuck(e); got != exitNothing {
		t.Fatalf("within the cooldown: %v", got)
	}
	now = now.Add(pathCooldownMax)
	if got := stuck(e); got != exitReconnect {
		t.Fatalf("later: %v, want reconnect only", got)
	}
	// An exit that never worked never restarts xray.
	e = &exitState{}
	for i := range 4 {
		if got := stuck(e); got == exitRestart {
			t.Fatalf("dead entry restarted xray on action %d", i)
		}
		now = now.Add(pathCooldownMax)
	}
	// An uplink outage is never held against the exit.
	e = &exitState{}
	for range 10 {
		if got := e.next(pathUnclear, 1, now); got != exitNothing {
			t.Fatalf("unclear: %v", got)
		}
	}
}

// A second session on the same key takes the live one's replies; the check
// notices and reconnects only that exit, without restarting xray or touching
// a stream through another entry.
func TestExitCheckReconnectsStalledWarp(t *testing.T) {
	needRealXray(t)
	web := startHTTPBytes(t, 64<<10)
	ob, _ := startWarpServer(t, web)
	useFreeXrayPorts(t)
	store, sup := newRealSupervisor(t)
	sup.chainURL = "http://198.18.0.1/bytes"
	sup.exitDirectURL = "http://" + web + "/bytes"
	sup.pathTimeout = 1500 * time.Millisecond
	other, _ := startSocks5(t)
	for _, e := range []xray.XrayEntry{
		{Name: "warp", Enabled: true, Outbound: ob},
		{Name: "other", Enabled: true, Outbound: socksMember(other)},
	} {
		if err := store.CreateEntry(&e); err != nil {
			t.Fatal(err)
		}
	}
	gate := freePort(t)
	if err := store.CreateInbound(&xray.Inbound{Name: "gate", Enabled: true, Protocol: "socks",
		Listen: "127.0.0.1", Port: gate, Target: "xray:other"}); err != nil {
		t.Fatal(err)
	}
	if err := sup.Reconcile(); err != nil {
		t.Fatal(err)
	}
	waitListening(t, gate)
	waitListening(t, xray.CheckPort)
	_, pid, _, _ := sup.wd.State()
	stream := dialVia(t, gate, startEcho(t))
	roundTrip(t, stream, "before")

	// Without the login nothing gets out through the check inbound.
	if _, err := xray.ProbeSocks(context.Background(), xray.CheckPort, nil, xray.ProbeOptions{URL: sup.chainURL, Timeout: time.Second}); err == nil {
		t.Fatal("check inbound works without a login")
	}
	ctx := context.Background()
	sup.CheckExits(ctx)
	if st := sup.exits["warp"]; st == nil || !st.worked {
		t.Fatalf("working exit not seen working: %+v", st)
	}

	// `emx entry test` goes through the live session, so it doesn't cut it.
	srv := &Server{store: store, sup: sup}
	rep, err := srv.Test(ctx, &emxv1.TestRequest{Kind: TestKindEntries, Url: sup.chainURL})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rep.Results {
		if r.Name == "warp" && r.Error != "" {
			t.Fatalf("entry test through the live exit: %s", r.Error)
		}
	}
	sup.CheckExits(ctx)
	if sup.exits["warp"].failing {
		t.Fatal("entry test broke the live exit")
	}

	stealWarpSession(t, ob)
	sup.CheckExits(ctx)
	t.Logf("after a second session on the same key: %+v", *sup.exits["warp"])

	// Whatever the second session did, replacing the outbound must give a
	// working exit and leave the rest alone.
	if err := sup.reconnectOutbound(xray.OutboundTag("warp")); err != nil {
		t.Fatal(err)
	}
	sup.CheckExits(ctx)
	if st := sup.exits["warp"]; st.failing || st.strikes != 0 {
		t.Fatalf("exit does not work after the reconnect: %+v", *st)
	}
	roundTrip(t, stream, "other entry's stream after the reconnect")
	if _, now, n, _ := sup.wd.State(); now != pid || n != 0 {
		t.Fatalf("xray restarted: pid %d → %d", pid, now)
	}

	// Removing the entry drops its check login: live, not a restart.
	es, _ := store.ListEntries()
	for _, e := range es {
		if e.Name == "warp" {
			if err := store.DeleteEntry(e.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := sup.Reconcile(); err != nil {
		t.Fatal(err)
	}
	if n, _ := sup.Counters(); n != 0 {
		t.Fatal("removing a WireGuard entry restarted xray")
	}
	roundTrip(t, stream, "after removing warp")
}

// stealWarpSession runs one download through a throwaway xray holding the
// same WireGuard key, then stops it.
func stealWarpSession(t *testing.T, ob string) {
	t.Helper()
	port := freePort(t)
	cfg, err := xray.BuildProbeConfig([]xray.ProbeItem{{Name: "thief", Outbound: ob}}, []int{port})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	bin, err := xraybin.Extract(dir)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "thief.json")
	if err := writeFileAtomic(path, cfg); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "run", "-c", path)
	cmd.Env = append(os.Environ(), "XRAY_LOCATION_ASSET="+dir)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	waitListening(t, port)
	if _, err := xray.ProbeSocks(context.Background(), port, nil, xray.ProbeOptions{URL: "http://198.18.0.1/bytes", Timeout: 5 * time.Second}); err != nil {
		t.Fatalf("second session: %v", err)
	}
}

func TestCheckInboundOnlyWithWireGuard(t *testing.T) {
	gen := func(es ...xray.XrayEntry) string {
		b, err := xray.Generate(es, nil, nil, xray.GenOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	wg := xray.XrayEntry{Name: "w", Enabled: true, Outbound: `{"protocol":"wireguard","settings":{}}`}
	if strings.Contains(gen(xray.XrayEntry{Name: "s", Enabled: true, Outbound: socksMember(1)}), xray.CheckTag) {
		t.Error("check inbound without a WireGuard entry")
	}
	if !strings.Contains(gen(wg), xray.CheckTag) {
		t.Error("no check inbound for a WireGuard entry")
	}
	wg.Dialer = "xray:s"
	if len(xray.CheckExits([]xray.XrayEntry{wg})) != 0 {
		t.Error("a master is not an exit to check")
	}
}
