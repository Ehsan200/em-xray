package daemon

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	emxv1 "github.com/ehsan200/em-xray/api/emxv1"
	"github.com/ehsan200/em-xray/core/xray"
)

func usePublicIPServices(t *testing.T, urls ...string) {
	t.Helper()
	old := publicIPServices
	publicIPServices = urls
	t.Cleanup(func() { publicIPServices = old })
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
