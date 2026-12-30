package daemon

import (
	"context"
	"io"
	"log"
	"net"
	"strconv"
	"testing"
	"time"

	emxv1 "github.com/ehsan200/em-xray/api/emxv1"
	"github.com/ehsan200/em-xray/core/xray"
)

// Disabling an inbound stops xray serving it but keeps the row — port, keys
// and target — so enabling it later brings back the same listener and links.
func TestInboundSetEnabledKeepsConfig(t *testing.T) {
	store, sup := newTestSupervisor(t)
	srv := &Server{store: store, sup: sup}
	in := &xray.Inbound{Name: "gate", Protocol: "vless", Port: 24443, Target: "direct", Enabled: true, UUID: "11111111-2222-4333-8444-555555555555"}
	if err := store.CreateInbound(in); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// Twice: the second call is a no-op, not an error.
	for range 2 {
		reply, err := srv.InboundSetEnabled(ctx, &emxv1.SetEnabledRequest{Id: uint32(in.ID), Enabled: false})
		if err != nil {
			t.Fatal(err)
		}
		if reply.Inbound.Enabled {
			t.Fatal("reply says the inbound is still enabled")
		}
	}
	got, err := store.GetInbound(in.ID)
	if err != nil {
		t.Fatalf("disabled inbound is gone: %v", err)
	}
	if got.Enabled || got.Port != in.Port || got.UUID != in.UUID || got.Target != in.Target {
		t.Fatalf("after disable = %+v, want the same row with Enabled=false", got)
	}
	ins, _ := store.ListInbounds()
	cfg, err := xray.Generate(nil, ins, nil, xray.GenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if lc, err := parseLiveConfig(cfg); err != nil {
		t.Fatal(err)
	} else if _, served := lc.inbounds[xray.InboundTag(in.Name)]; served {
		t.Fatal("disabled inbound is still in the xray config")
	}

	if _, err := srv.InboundSetEnabled(ctx, &emxv1.SetEnabledRequest{Id: 9999, Enabled: false}); err == nil {
		t.Fatal("unknown id accepted")
	}
}

// A backup taken with an inbound switched off must not open that listener
// again when it is restored.
func TestImportKeepsInboundDisabled(t *testing.T) {
	store, sup := newTestSupervisor(t)
	srv := &Server{store: store, sup: sup, fetcher: NewSubFetcher(store, log.New(io.Discard, "", 0), func() {})}
	in := &xray.Inbound{Name: "gate", Protocol: "socks", Listen: "127.0.0.1", Port: 24080, Target: "direct", Enabled: true}
	if err := store.CreateInbound(in); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := srv.InboundSetEnabled(ctx, &emxv1.SetEnabledRequest{Id: uint32(in.ID), Enabled: false}); err != nil {
		t.Fatal(err)
	}
	backup, err := srv.ExportConfig(ctx, &emxv1.Empty{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.ImportConfig(ctx, &emxv1.ImportRequest{Json: backup.Json, Replace: true}); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetInboundByName("gate")
	if err != nil {
		t.Fatal(err)
	}
	if got.Enabled {
		t.Fatal("restore re-enabled an inbound the backup had disabled")
	}
}

// Against the real xray: a disabled inbound stops listening while the others
// keep serving, and enabling it brings the same port back.
func TestInboundDisableOnRealXray(t *testing.T) {
	needRealXray(t)
	useFreeXrayPorts(t)
	store, sup := newRealSupervisor(t)
	srv := &Server{store: store, sup: sup}
	echo := startEcho(t)
	keep := &xray.Inbound{Name: "keep", Protocol: "socks", Listen: "127.0.0.1", Port: freePort(t), Target: "direct", Enabled: true}
	gate := &xray.Inbound{Name: "gate", Protocol: "socks", Listen: "127.0.0.1", Port: freePort(t), Target: "direct", Enabled: true}
	for _, in := range []*xray.Inbound{keep, gate} {
		if err := store.CreateInbound(in); err != nil {
			t.Fatal(err)
		}
	}
	if err := sup.Reconcile(); err != nil {
		t.Fatal(err)
	}
	waitListening(t, keep.Port)
	waitListening(t, gate.Port)
	through := func(port int) {
		t.Helper()
		c := dialVia(t, port, echo)
		defer c.Close()
		roundTrip(t, c, "hello")
	}
	through(gate.Port)

	ctx := context.Background()
	set := func(on bool) {
		t.Helper()
		if _, err := srv.InboundSetEnabled(ctx, &emxv1.SetEnabledRequest{Id: uint32(gate.ID), Enabled: on}); err != nil {
			t.Fatal(err)
		}
	}
	set(false)
	closed := false
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(gate.Port)), time.Second)
		if err != nil {
			closed = true
			break
		}
		c.Close()
	}
	if !closed {
		t.Fatal("disabled inbound still accepts connections")
	}
	waitListening(t, keep.Port)
	through(keep.Port)

	set(true)
	waitListening(t, gate.Port)
	through(gate.Port)
}
