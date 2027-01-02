package daemon

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	emxv1 "github.com/ehsan200/em-xray/api/emxv1"
	"github.com/ehsan200/em-xray/core/xray"
)

// revSide is one of the two servers of a tunnel, each with its own xray. The
// loopback ports are package variables, so use() switches them before anything
// that generates a config or talks to the api.
type revSide struct {
	t                         *testing.T
	store                     *xray.Store
	sup                       *Supervisor
	srv                       *Server
	api, slot, metrics, check int
}

func newRevSide(t *testing.T) *revSide {
	s := &revSide{t: t, api: freePort(t), metrics: freePort(t), check: freePort(t), slot: freePortRange(t, 4)}
	s.store, s.sup = newRealSupervisor(t)
	s.srv = &Server{store: s.store, sup: s.sup}
	return s
}

func (s *revSide) use() *Server {
	xray.ApiPort, xray.SlotPortStart, xray.MetricsPort, xray.CheckPort = s.api, s.slot, s.metrics, s.check
	return s.srv
}

func (s *revSide) up() {
	s.t.Helper()
	s.use()
	if !waitRunning(s.sup, 10*time.Second) {
		s.t.Fatal("xray did not start")
	}
	if err := s.sup.waitAPIReady(10 * time.Second); err != nil {
		s.t.Fatal(err)
	}
}

func fetchVia(proxy, target string) error {
	u, _ := url.Parse(proxy)
	c := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{Proxy: http.ProxyURL(u), DisableKeepAlives: true}}
	resp, err := c.Get(target)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, err = io.Copy(io.Discard, resp.Body)
	if err == nil && resp.StatusCode != http.StatusNoContent {
		return &url.Error{Op: "get", URL: target, Err: io.ErrUnexpectedEOF}
	}
	return err
}

func eventually(t *testing.T, what string, f func() error) {
	t.Helper()
	var err error
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		if err = f(); err == nil {
			return
		}
	}
	t.Fatalf("%s: %v", what, err)
}

// The whole chain over two real xrays, set up from either server: a user's
// proxy on the internal server comes out at the external one, and nowhere else.
func TestReverseTunnelOnRealXray(t *testing.T) {
	needRealXray(t)
	useFreeXrayPorts(t) // restores the port variables afterwards
	lo, _ := ifaceNames(t)
	if lo == "" {
		t.Skip("no loopback interface")
	}
	ctx := context.Background()
	web := startHTTP204(t)
	target := "http://" + web + "/generate_204"
	byName := "http://localhost:" + web[strings.LastIndex(web, ":")+1:] + "/generate_204"
	realityDest := startTLS13(t)

	for _, startOn := range []string{"internal", "external"} {
		t.Run("started on "+startOn, func(t *testing.T) {
			internal, external := newRevSide(t), newRevSide(t)
			port := freePort(t)
			var tunID uint32
			var link string
			if startOn == "internal" {
				r, err := internal.use().InboundAdd(ctx, &emxv1.InboundAddRequest{Name: "tun", Target: "tunnel", PublicHost: "127.0.0.1", Port: int32(port)})
				if err != nil {
					t.Fatal(err)
				}
				tunID, link = r.Inbound.Id, r.Inbound.ShareLink
			} else {
				code, l, err := xray.NewTunnelFromExternal(xray.TunnelSpec{Name: "tun", Template: xray.TunnelTLS, Host: "127.0.0.1", Port: port})
				if err != nil {
					t.Fatal(err)
				}
				r, err := internal.use().InboundAdd(ctx, &emxv1.InboundAddRequest{TunnelCode: code})
				if err != nil {
					t.Fatal(err)
				}
				tunID, link = r.Inbound.Id, l
			}
			// REALITY borrows a local TLS server here, so the test needs no internet.
			in, err := internal.store.GetInbound(uint(tunID))
			if err != nil {
				t.Fatal(err)
			}
			in.RealityDest = realityDest
			if err := internal.store.UpdateInbound(in); err != nil {
				t.Fatal(err)
			}
			users, err := internal.srv.InboundAdd(ctx, &emxv1.InboundAddRequest{Name: "users", Template: "socks", Target: "reverse:tun", Port: int32(freePort(t))})
			if err != nil {
				t.Fatal(err)
			}
			internal.up()
			at := "127.0.0.1:" + strconv.Itoa(int(users.Inbound.Port))
			waitListening(t, int(users.Inbound.Port))

			if err := fetchVia("socks5://"+at, target); err == nil {
				t.Fatal("traffic got out with no external server connected")
			}
			// An unrelated inbound keeps the external xray running later on.
			if _, err := external.use().InboundAdd(ctx, &emxv1.InboundAddRequest{Name: "other", Template: "socks", Target: "direct", Port: int32(freePort(t))}); err != nil {
				t.Fatal(err)
			}
			ent, err := external.srv.EntryAdd(ctx, &emxv1.EntryAddRequest{Name: "tun", Link: link, Reverse: "iface:" + lo})
			if err != nil {
				t.Fatal(err)
			}
			external.up()
			eventually(t, "socks through the tunnel", func() error { return fetchVia("socks5://"+at, target) })
			if err := fetchVia("http://"+at, target); err != nil {
				t.Fatalf("http proxy on the same port: %v", err)
			}
			internal.use()
			if r, err := internal.srv.TunnelTest(ctx, &emxv1.TunnelTestRequest{Id: tunID, Url: target}); err != nil || r.Error != "" {
				t.Fatalf("tunnel test: %v %v", r, err)
			}
			if _, err := internal.srv.InboundRemove(ctx, &emxv1.IdRequest{Id: tunID}); err == nil {
				t.Fatal("removed a tunnel an inbound still uses")
			}

			// Leaving by the external server's own internet, its loopback is off
			// limits, by address and by name.
			if _, err := external.use().EntrySetReverse(ctx, &emxv1.EntryReverseRequest{Id: ent.Entry.Id, Target: "direct"}); err != nil {
				t.Fatal(err)
			}
			external.up()
			time.Sleep(4 * time.Second) // the tunnel reconnects within about 3s
			for _, u := range []string{target, byName} {
				if err := fetchVia("socks5h://"+at, u); err == nil {
					t.Fatalf("%s on the external server is reachable through the tunnel", u)
				}
			}
			if _, err := external.srv.EntrySetReverse(ctx, &emxv1.EntryReverseRequest{Id: ent.Entry.Id, Target: "iface:" + lo}); err != nil {
				t.Fatal(err)
			}
			external.up()
			eventually(t, "back through the interface", func() error { return fetchVia("socks5h://"+at, byName) })

			// Removing the external end must really end it: xray itself keeps
			// serving a tunnel whose outbound is removed through the api.
			if _, err := external.srv.EntryRemove(ctx, &emxv1.IdRequest{Id: ent.Entry.Id}); err != nil {
				t.Fatal(err)
			}
			external.up()
			time.Sleep(time.Second)
			if err := fetchVia("socks5://"+at, target); err == nil {
				t.Fatal("the tunnel still works after the external end was removed")
			}
		})
	}
}

func TestReverseRefusals(t *testing.T) {
	store, sup := newTestSupervisor(t)
	srv := &Server{store: store, sup: sup}
	tun, err := xray.NewInboundFromTemplate("tun", xray.TunnelReality, xray.TargetTunnel)
	if err != nil {
		t.Fatal(err)
	}
	tun.Port = freePort(t)
	if err := store.CreateInbound(tun); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateEntry(&xray.XrayEntry{Name: "ext", Enabled: true, Outbound: `{"protocol":"vless"}`, Reverse: "direct"}); err != nil {
		t.Fatal(err)
	}
	if got, err := srv.checkTarget("reverse:tun"); err != nil || got != "reverse:tun" {
		t.Fatalf("reverse:tun → %q, %v", got, err)
	}
	for _, bad := range []string{"reverse:ghost", "xray:ext"} {
		if _, err := srv.checkTarget(bad); err == nil {
			t.Errorf("target %s accepted", bad)
		}
	}
	for _, bad := range []string{"reverse:tun", "tunnel"} {
		if _, err := srv.checkReverseTarget(bad); err == nil {
			t.Errorf("final internet by %s accepted", bad)
		}
	}
	if err := srv.validateDialer("xray:ext", "m"); err == nil {
		t.Error("a reverse tunnel accepted as a pool member")
	}
	next := *tun
	next.Target = "direct"
	if checkTunnelChange(*tun, next) == nil || checkTunnelChange(next, *tun) == nil {
		t.Error("an inbound changed to or from a tunnel")
	}
	again := *tun
	again.Name = "tun2"
	if err := srv.checkNewTunnel(again); err == nil || !strings.Contains(err.Error(), "already used") {
		t.Errorf("port clash: %v", err)
	}
	if _, err := srv.InboundUserAdd(context.Background(), &emxv1.InboundUserAddRequest{InboundId: uint32(tun.ID), Name: "u"}); err == nil {
		t.Error("user added to a tunnel inbound")
	}
}

func TestPlanLiveRestartsForReverse(t *testing.T) {
	cfg := func(obs, strategy string) liveConfig {
		lc, err := parseLiveConfig([]byte(`{"inbounds":[],"outbounds":[{"tag":"block","protocol":"blackhole"}` + obs + `],"routing":{"domainStrategy":"` + strategy + `"}}`))
		if err != nil {
			t.Fatal(err)
		}
		return lc
	}
	rev := `,{"tag":"out-t","protocol":"vless","settings":{"address":"a","reverse":{"tag":"revin-t"}}}`
	if p := planLive(cfg("", ""), cfg(rev, "")); p.restart {
		t.Errorf("adding a tunnel restarts: %s", p.why)
	}
	if p := planLive(cfg(rev, ""), cfg("", "")); !p.restart {
		t.Error("removing a tunnel does not restart")
	}
	if p := planLive(cfg(rev, ""), cfg(strings.Replace(rev, `"a"`, `"b"`, 1), "")); !p.restart {
		t.Error("changing a tunnel does not restart")
	}
	if p := planLive(cfg("", ""), cfg("", "IPOnDemand")); !p.restart {
		t.Error("a new domain strategy does not restart")
	}
}
