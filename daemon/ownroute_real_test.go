package daemon

import (
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/ehsan200/em-xray/core/xray"
	"github.com/ehsan200/em-xray/internal/selfupdate"
)

// Against the real xray: what `emx update` falls back to. Every entry carries
// emx's own requests over loopback with no inbound aimed at it, and a master's
// still go through its pool.
func TestOwnConfigsCarryUpdateTraffic(t *testing.T) {
	needRealXray(t)
	useFreeXrayPorts(t)
	store, sup := newRealSupervisor(t)
	web := startHTTP204(t)
	sup.probeURL = "http://" + web + "/generate_204"
	plain, viaPlain := startSocks5(t)
	node, viaNode := startSocks5(t)
	server, viaServer := startSocks5(t)
	for _, e := range []xray.XrayEntry{
		{Name: "plain", Enabled: true, Outbound: socksMember(plain)},
		{Name: "node", Enabled: true, Outbound: socksMember(node)},
		{Name: "m", Enabled: true, Dialer: "xray:node", Outbound: socksMember(server)},
	} {
		if err := store.CreateEntry(&e); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.CreateInbound(&xray.Inbound{Name: "gate", Enabled: true, Protocol: "socks",
		Listen: "127.0.0.1", Port: freePort(t), Target: "xray:plain"}); err != nil {
		t.Fatal(err)
	}
	if err := sup.Reconcile(); err != nil {
		t.Fatal(err)
	}
	waitListening(t, xray.CheckPort)
	raw, err := os.ReadFile(sup.paths.XrayConfig())
	if err != nil {
		t.Fatal(err)
	}
	proxies, err := xray.ExitProxies(raw)
	if err != nil || len(proxies) != 3 {
		t.Fatalf("proxies = %+v, %v; want one per entry", proxies, err)
	}
	for _, p := range proxies {
		nodeBefore, plainBefore, serverBefore := viaNode(), viaPlain(), viaServer()
		c, err := selfupdate.NewClient(p.Addr, p.User, p.Pass)
		if err != nil {
			t.Fatal(err)
		}
		c.Timeout = 10 * time.Second
		resp, err := c.Get("http://" + web + "/generate_204")
		if err != nil {
			t.Fatalf("through %s: %v", p.Name, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent {
			t.Errorf("through %s: %s", p.Name, resp.Status)
		}
		switch p.Name {
		case "plain":
			if viaPlain() == plainBefore {
				t.Error("plain: not carried by its server")
			}
		case "m":
			if viaServer() == serverBefore || viaNode() == nodeBefore {
				t.Error("m: not carried by its server through its pool")
			}
		}
	}
}
