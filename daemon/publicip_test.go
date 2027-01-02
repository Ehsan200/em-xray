package daemon

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	emxv1 "github.com/ehsan200/em-xray/api/emxv1"
	"github.com/ehsan200/em-xray/core/xray"
)

func usePublicIPServices(t *testing.T, urls ...string) {
	t.Helper()
	old, oldRoute, oldCard := publicIPServices, routeIP, cardIP
	none := func() string { return "" }
	publicIPServices, routeIP, cardIP = urls, none, none
	t.Cleanup(func() { publicIPServices, routeIP, cardIP = old, oldRoute, oldCard })
}

func serverWithInbounds(t *testing.T, n int) *Server {
	t.Helper()
	store, err := xray.Open(t.TempDir() + "/emx.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	for i := range n {
		in := &xray.Inbound{Name: fmt.Sprintf("in-%d", i), Protocol: "vless", Port: 20000 + i, UUID: "u", Target: "direct", Enabled: true}
		if err := store.CreateInbound(in); err != nil {
			t.Fatal(err)
		}
	}
	return &Server{store: store}
}

// Listing must answer well inside the CLI's 3s budget when the server can't
// reach any IP echo service, however many inbounds need the address.
func TestInboundListDoesNotWaitOnUnreachableIPServices(t *testing.T) {
	var hits atomic.Int32
	hang := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		<-r.Context().Done()
	}))
	t.Cleanup(hang.Close)
	usePublicIPServices(t, hang.URL)
	srv := serverWithInbounds(t, 3)

	start := time.Now()
	reply, err := srv.InboundList(context.Background(), &emxv1.Empty{})
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 2500*time.Millisecond {
		t.Errorf("list took %s, the CLI gives up at 3s", took)
	}
	if len(reply.Inbounds) != 3 {
		t.Errorf("got %d inbounds, want 3", len(reply.Inbounds))
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("%d lookups for one list, want 1", n)
	}
}

func TestPublicIPCachedOnceDetected(t *testing.T) {
	var hits atomic.Int32
	echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		io.WriteString(w, "203.0.113.7\n")
	}))
	t.Cleanup(echo.Close)
	usePublicIPServices(t, echo.URL)
	srv := &Server{}
	for range 3 {
		if ip := srv.publicIP(); ip != "203.0.113.7" {
			t.Fatalf("public IP = %q", ip)
		}
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("%d lookups, want 1", n)
	}
}

// A server without internet access still has its address in its links.
func TestPublicIPWithoutInternet(t *testing.T) {
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	for name, set := range map[string]func(){
		"default route": func() { routeIP = func() string { return "203.0.113.9" } },
		"other card":    func() { cardIP = func() string { return "203.0.113.9" } },
	} {
		t.Run(name, func(t *testing.T) {
			usePublicIPServices(t, down.URL)
			set()
			srv := serverWithInbounds(t, 1)
			reply, err := srv.InboundList(context.Background(), &emxv1.Empty{})
			if err != nil {
				t.Fatal(err)
			}
			if link := reply.Inbounds[0].ShareLink; !strings.Contains(link, "@203.0.113.9:20000") {
				t.Errorf("link = %s", link)
			}
		})
	}
}

func TestPublicIPv4(t *testing.T) {
	for ip, want := range map[string]string{
		"37.1.2.3": "37.1.2.3", "::ffff:37.1.2.3": "37.1.2.3",
		"10.0.0.5": "", "172.16.0.2": "", "192.168.1.2": "", "100.64.0.1": "", "127.0.0.1": "",
		"169.254.1.1": "", "198.18.0.1": "", "0.0.0.0": "", "255.255.255.255": "", "2001:db8::1": "",
	} {
		if got := publicIPv4(net.ParseIP(ip)); got != want {
			t.Errorf("publicIPv4(%s) = %q, want %q", ip, got, want)
		}
	}
}
