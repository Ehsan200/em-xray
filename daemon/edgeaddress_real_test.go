package daemon

import (
	"context"
	"testing"
	"time"

	emxv1 "github.com/ehsan200/em-xray/api/emxv1"
	"github.com/ehsan200/em-xray/core/xray"
)

// Against the real xray: one entry tested through several addresses passes
// only on the ones that reach its server, honors the interface, and after
// EntrySetAddress the stored entry itself works.
func TestEdgeAddressesOnRealXray(t *testing.T) {
	needRealXray(t)
	useFreeXrayPorts(t)
	target := "http://" + startHTTP204(t) + "/generate_204"
	lo, other := ifaceNames(t)
	store, sup := newRealSupervisor(t)
	oldCert := xray.TLSCertFunc
	installTLSCertGen(sup.paths)
	t.Cleanup(func() { xray.TLSCertFunc = oldCert })
	srv := &Server{store: store, sup: sup}

	in, err := xray.NewInboundFromTemplate("edge", "vless-tls-ws", "direct")
	if err != nil {
		t.Fatal(err)
	}
	in.Listen, in.Port = "127.0.0.1", freePort(t)
	if err := store.CreateInbound(in); err != nil {
		t.Fatal(err)
	}
	pl, err := xray.ParseLink(xray.ShareLink(*in, "edge.invalid"))
	if err != nil {
		t.Fatal(err)
	}
	e := &xray.XrayEntry{Name: "fronted", Enabled: true, Outbound: string(pl.Outbound)}
	if err := store.CreateEntry(e); err != nil {
		t.Fatal(err)
	}
	if err := sup.Reconcile(); err != nil {
		t.Fatal(err)
	}
	waitListening(t, in.Port)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	test := func(via string, addrs ...string) map[string]string {
		t.Helper()
		reply, err := srv.Test(ctx, &emxv1.TestRequest{
			Kind: TestKindEntry, Id: uint32(e.ID), Addresses: addrs, Via: via, Url: target, TimeoutSec: 4,
		})
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, r := range reply.Results {
			got[r.Name] = r.Error
		}
		return got
	}
	got := test("", "edge.invalid", "127.0.0.1")
	if got["127.0.0.1"] != "" || got["edge.invalid"] == "" {
		t.Fatalf("results %q: want only 127.0.0.1 to pass", got)
	}
	if got := test("iface:"+lo, "127.0.0.1"); got["127.0.0.1"] != "" {
		t.Errorf("through %s: %s", lo, got["127.0.0.1"])
	}
	if other != "" {
		if got := test("iface:"+other, "127.0.0.1"); got["127.0.0.1"] == "" {
			t.Errorf("reached loopback through %s: interface ignored", other)
		}
	}

	if _, err := srv.EntrySetAddress(ctx, &emxv1.EntryAddressRequest{Id: uint32(e.ID), Address: "127.0.0.1", Via: "iface:nosuchif0"}); err == nil {
		t.Error("missing interface accepted")
	}
	if _, err := srv.EntrySetAddress(ctx, &emxv1.EntryAddressRequest{Id: uint32(e.ID), Address: "127.0.0.1", Via: "iface:" + lo}); err != nil {
		t.Fatal(err)
	}
	reply, err := srv.Test(ctx, &emxv1.TestRequest{Kind: TestKindEntry, Id: uint32(e.ID), Url: target, TimeoutSec: 4})
	if err != nil || reply.Results[0].Error != "" {
		t.Fatalf("entry after the switch: %v, %v", reply, err)
	}
	stored, _ := store.GetEntry(e.ID)
	if h, _, _ := xray.OutboundEndpoint(stored.Outbound); h != "127.0.0.1" || stored.Via != "iface:"+lo {
		t.Errorf("stored %s via %s", stored.Outbound, stored.Via)
	}

	e.Dialer = "xray:other"
	if err := store.UpdateEntry(e); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Test(ctx, &emxv1.TestRequest{Kind: TestKindEntry, Id: uint32(e.ID), Addresses: []string{"127.0.0.1"}}); err == nil {
		t.Error("address test of a master accepted")
	}
}
