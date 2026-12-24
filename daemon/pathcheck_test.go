package daemon

import (
	"context"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/ehsan200/em-xray/core/xray"
)

func TestJudgePath(t *testing.T) {
	for _, c := range []struct {
		name   string
		live   []bool
		direct [][]bool
		want   pathVerdict
	}{
		{"one master gets through", []bool{false, true}, [][]bool{{true, true}, {true}}, pathOK},
		{"nodes work, xray doesn't", []bool{false, false}, [][]bool{{false, true}, {true, true}}, pathStuck},
		{"a node each is bad", []bool{false, false}, [][]bool{{false, true}, {true, false}}, pathUnclear},
		{"everything down", []bool{false}, [][]bool{{false, false}}, pathUnclear},
		{"no node to compare", []bool{false}, [][]bool{nil}, pathUnclear},
	} {
		if got := judgePath(c.live, c.direct); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestPathStateStrikesAndCooldown(t *testing.T) {
	var p pathState
	now := time.Now()
	stuck := func(n, pid int) (restarted bool) {
		for range n {
			restarted = p.observe(pathStuck, pid, now)
		}
		return restarted
	}
	if stuck(pathStrikes-1, 1) {
		t.Fatal("restarted early")
	}
	p.observe(pathOK, 1, now)
	if stuck(pathStrikes-1, 1) {
		t.Fatal("a success must clear the strikes")
	}
	p.observe(pathUnclear, 1, now)
	if !stuck(1, 1) {
		t.Fatal("an unclear round must not clear the strikes")
	}
	// New process, still stuck: held back until the cooldown ends.
	if stuck(pathStrikes+2, 2) {
		t.Fatal("restarted within the cooldown")
	}
	now = now.Add(pathCooldownMin)
	if !stuck(1, 2) || p.cooldown != 2*pathCooldownMin {
		t.Fatalf("want a restart and a doubled cooldown, got %v", p.cooldown)
	}
	now = now.Add(2 * pathCooldownMin)
	if stuck(1, 3) {
		t.Fatal("strikes must not carry over to a new process")
	}
	p.observe(pathOK, 3, now)
	if !stuck(pathStrikes, 3) || p.cooldown != pathCooldownMin {
		t.Fatalf("recovery must reset the cooldown, got %v", p.cooldown)
	}
}

func TestPathTargetsSkipsWireguardAndUnranked(t *testing.T) {
	members := []xray.SlotMember{{Key: "a", Outbound: socksMember(1)}, {Key: "b", Outbound: socksMember(2)}, {Key: "c", Outbound: socksMember(3)}}
	entries := []xray.XrayEntry{
		{Name: "M", Enabled: true, Dialer: "xray:a", Outbound: socksMember(9)},
		{Name: "W", Enabled: true, Dialer: "xray:a", Outbound: `{"protocol":"wireguard","settings":{}}`},
		{Name: "U", Enabled: true, Dialer: "xray:b", Outbound: socksMember(9)},
	}
	got := pathTargets([]xray.Slot{
		{Master: "M", Aliases: []string{"W"}, Members: members, Picked: []string{"a", "b", "c"}, Active: 2},
		{Master: "U", Index: 1, Members: members},
	}, entries)
	if len(got) != 1 || got[0].master != "M" || len(got[0].active) != 2 {
		t.Fatalf("targets = %+v", got)
	}
}

// A frozen xray (SIGSTOP on the test's own child) is restarted; dead nodes
// behind a working one are not a reason to.
func TestPathCheckRestartsStuckXray(t *testing.T) {
	needRealXray(t)
	useFreeXrayPorts(t)
	store, sup := newRealSupervisor(t)
	web := startHTTPBytes(t, 64<<10)
	sup.probeURL = "http://" + web + "/generate_204"
	sup.chainURL = "http://" + web + "/bytes"
	sup.pathTimeout = 2 * time.Second
	if err := store.SetSetting(xray.SettingProbeInterval, strconv.Itoa(xray.MinProbeIntervalSec)); err != nil {
		t.Fatal(err)
	}
	node, _ := startSocks5(t)
	server, _ := startSocks5(t)
	for _, e := range []xray.XrayEntry{
		{Name: "n1", Enabled: true, Outbound: socksMember(node)},
		{Name: "M", Enabled: true, Dialer: "xray:n1", Outbound: socksMember(server)},
	} {
		if err := store.CreateEntry(&e); err != nil {
			t.Fatal(err)
		}
	}
	gate := freePort(t)
	if err := store.CreateInbound(&xray.Inbound{Name: "gate", Enabled: true, Protocol: "socks", Listen: "127.0.0.1", Port: gate, Target: "master:M"}); err != nil {
		t.Fatal(err)
	}
	if err := sup.Reconcile(); err != nil {
		t.Fatal(err)
	}
	waitListening(t, gate)
	waitObservatory(t, func(b map[string]nodeStatus) bool { return b[xray.SlotMemberTag(0, "xray-n1")].Alive })
	ctx := context.Background()
	sup.PollNodeHealth(ctx)

	if v, ok := sup.probePath(ctx); !ok || v != pathOK {
		t.Fatalf("working xray: verdict %v ok %v", v, ok)
	}
	_, pid, _, _ := sup.wd.State()
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	for i := range pathStrikes {
		if _, now, _, _ := sup.wd.State(); now != pid {
			t.Fatalf("restarted after %d rounds", i)
		}
		sup.CheckPath(ctx)
	}
	_, now, _, _ := sup.wd.State()
	if now == pid || now == 0 {
		t.Fatalf("stuck xray not restarted (pid %d)", now)
	}
	if _, _, _, n, _ := sup.XrayHealth(); n != 1 {
		t.Errorf("health restarts = %d, want 1", n)
	}
	waitListening(t, gate)
	c := dialVia(t, gate, startEcho(t))
	defer c.Close()
	if err := tryRoundTrip(c, "after restart"); err != nil {
		t.Fatalf("traffic after the restart: %v", err)
	}
}
