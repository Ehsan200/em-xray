package main

import (
	"bytes"
	"context"
	"io"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	emxv1 "github.com/ehsan200/em-xray/api/emxv1"
	"github.com/ehsan200/em-xray/internal/cfscan"
	"google.golang.org/grpc"
)

// scanDaemon answers the calls runScan makes, recording the ones that matter.
type scanDaemon struct {
	emxv1.DaemonClient
	entry   *emxv1.EntryInfo
	config  string
	latency map[string]int32 // address → ms; missing = fails
	tested  *emxv1.TestRequest
	vpns    []*emxv1.VpnInfo
	set     *emxv1.EntryAddressRequest
}

func (d *scanDaemon) EntryList(context.Context, *emxv1.Empty, ...grpc.CallOption) (*emxv1.EntryListReply, error) {
	return &emxv1.EntryListReply{Entries: []*emxv1.EntryInfo{d.entry}}, nil
}

func (d *scanDaemon) EntryGetConfig(context.Context, *emxv1.IdRequest, ...grpc.CallOption) (*emxv1.ConfigReply, error) {
	return &emxv1.ConfigReply{Json: d.config}, nil
}

func (d *scanDaemon) VpnList(context.Context, *emxv1.Empty, ...grpc.CallOption) (*emxv1.VpnListReply, error) {
	return &emxv1.VpnListReply{Vpns: d.vpns}, nil
}

func (d *scanDaemon) Test(_ context.Context, req *emxv1.TestRequest, _ ...grpc.CallOption) (*emxv1.TestReply, error) {
	if slices.Contains(req.Addresses, "site.example.com") {
		d.tested = req // not the finalists' round
	}
	var reply emxv1.TestReply
	for _, a := range req.Addresses {
		r := &emxv1.TestResult{Name: a, LatencyMs: d.latency[a]}
		if r.LatencyMs == 0 {
			r.Error = "timeout"
		}
		reply.Results = append(reply.Results, r)
	}
	return &reply, nil
}

func (d *scanDaemon) EntrySetAddress(_ context.Context, req *emxv1.EntryAddressRequest, _ ...grpc.CallOption) (*emxv1.EntryReply, error) {
	d.set = req
	return &emxv1.EntryReply{Entry: d.entry}, nil
}

const scanEntryJSON = `{"protocol":"vless","settings":{"vnext":[{"address":"site.example.com","port":2087,"users":[{"id":"u"}]}]},` +
	`"streamSettings":{"network":"ws","security":"tls","sockopt":{"interface":"ppp0"}}}`

func TestRunScanAppliesBestOfEntry(t *testing.T) {
	old := cfScan
	t.Cleanup(func() { cfScan = old })
	var got cfscan.Options
	cfScan = func(_ context.Context, _ []netip.Addr, o cfscan.Options) ([]cfscan.Hit, error) {
		got = o
		var hits []cfscan.Hit
		for i, a := range []string{"104.16.0.1", "104.17.0.1", "104.18.0.1"} {
			hits = append(hits, cfscan.Hit{Addr: netip.MustParseAddr(a), RTT: time.Duration(i+1) * time.Millisecond})
		}
		return hits, nil
	}
	// The quickest to connect carries nothing; the slowest carries best.
	d := &scanDaemon{entry: &emxv1.EntryInfo{Id: 3, Name: "fronted"}, config: scanEntryJSON,
		latency: map[string]int32{"104.17.0.1": 400, "104.18.0.1": 200}}
	o := scanOpts{entryID: 3, perSubnet: -1, rate: 1000, test: 10, apply: true}
	var out bytes.Buffer
	if err := runScan(context.Background(), d, &out, io.Discard, o); err != nil {
		t.Fatal(err)
	}
	if got.Port != 2087 || got.Iface != "ppp0" {
		t.Errorf("scanned port %d via %q, want the entry's 2087 via ppp0", got.Port, got.Iface)
	}
	if d.tested.Addresses[0] != "site.example.com" || len(d.tested.Addresses) != 4 || d.tested.Via != "iface:ppp0" || d.tested.Download {
		t.Errorf("tested %v via %q", d.tested.Addresses, d.tested.Via)
	}
	if d.set == nil || d.set.Address != "104.18.0.1" || d.set.Via != "iface:ppp0" {
		t.Errorf("applied %v", d.set)
	}
	if !strings.Contains(out.String(), "2 of 4 carried") || !strings.Contains(out.String(), "current, FAIL: timeout") {
		t.Errorf("output:\n%s", out.String())
	}

	// Through a VPN: its interface is scanned, and the entry is bound to the
	// VPN by name, since the interface may be another after a reconnect.
	d.vpns = []*emxv1.VpnInfo{{Name: "other", Iface: "tun3"}, {Name: "office", Iface: "ppp4"}}
	o.via = "vpn:office"
	if err := runScan(context.Background(), d, &out, io.Discard, o); err != nil {
		t.Fatal(err)
	}
	if got.Iface != "ppp4" || d.tested.Via != "vpn:office" || d.set.Via != "vpn:office" {
		t.Errorf("scanned %q, tested %q, applied %q", got.Iface, d.tested.Via, d.set.Via)
	}
	o.via = ""

	// Nothing carries: nothing may change.
	d.latency, d.set = nil, nil
	if err := runScan(context.Background(), d, io.Discard, io.Discard, o); err == nil || d.set != nil {
		t.Errorf("err %v, applied %v; want a failure and no change", err, d.set)
	}
}

func TestRunScanRefusesBeforeScanning(t *testing.T) {
	old := cfScan
	t.Cleanup(func() { cfScan = old })
	cfScan = func(context.Context, []netip.Addr, cfscan.Options) ([]cfscan.Hit, error) {
		t.Error("scanned")
		return nil, nil
	}
	reality := strings.Replace(scanEntryJSON, `"tls"`, `"reality"`, 1)
	for name, tc := range map[string]struct {
		d *scanDaemon
		o scanOpts
	}{
		"master":     {&scanDaemon{entry: &emxv1.EntryInfo{Id: 3, IsMaster: true}, config: scanEntryJSON}, scanOpts{entryID: 3}},
		"reality":    {&scanDaemon{entry: &emxv1.EntryInfo{Id: 3}, config: reality}, scanOpts{entryID: 3}},
		"other port": {&scanDaemon{entry: &emxv1.EntryInfo{Id: 3}, config: scanEntryJSON}, scanOpts{entryID: 3, port: 443}},
		"vpn down":   {&scanDaemon{entry: &emxv1.EntryInfo{Id: 3, Via: "vpn:office"}, config: scanEntryJSON, vpns: []*emxv1.VpnInfo{{Name: "office"}}}, scanOpts{entryID: 3}},
		"no vpn":     {&scanDaemon{entry: &emxv1.EntryInfo{Id: 3}, config: scanEntryJSON}, scanOpts{entryID: 3, via: "vpn:gone"}},
		"no entry":   {&scanDaemon{entry: &emxv1.EntryInfo{Id: 3}, config: scanEntryJSON}, scanOpts{entryID: 4}},
	} {
		tc.o.rate, tc.o.test = 1000, 10
		if err := runScan(context.Background(), tc.d, io.Discard, io.Discard, tc.o); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// Two leaders swap places when measured alone, and one that fails then loses
// its lead.
func TestFinalists(t *testing.T) {
	good := []*emxv1.TestResult{{Name: "a", LatencyMs: 700}, {Name: "b", LatencyMs: 710}, {Name: "c", LatencyMs: 720}, {Name: "d", LatencyMs: 730}, {Name: "e", LatencyMs: 740}, {Name: "f", LatencyMs: 750}}
	d := &scanDaemon{latency: map[string]int32{"b": 20, "c": 30, "d": 10, "e": 40}}
	var got []string
	for _, r := range finalists(context.Background(), d, scanOpts{entryID: 3}, good) {
		got = append(got, r.Name)
	}
	if strings.Join(got, "") != "dbcefa" {
		t.Errorf("order %v", got)
	}
}

func TestCompareRoutes(t *testing.T) {
	old := cfScan
	t.Cleanup(func() { cfScan = old })
	var from []string
	cfScan = func(_ context.Context, _ []netip.Addr, o cfscan.Options) ([]cfscan.Hit, error) {
		from = append(from, o.Iface)
		return []cfscan.Hit{{Addr: netip.MustParseAddr("104.16.0.1"), RTT: time.Millisecond}}, nil
	}
	// Only the fake SNI through office works.
	d := &routeDaemon{scanDaemon{entry: &emxv1.EntryInfo{Id: 3, Name: "fronted"}, config: scanEntryJSON,
		vpns: []*emxv1.VpnInfo{{Name: "office", Iface: "ppp4"}, {Name: "down"}}}}
	o := scanOpts{entryID: 3, perSubnet: -1, rate: 1000, test: 10}
	e, err := scanEntry(context.Background(), d, &o)
	if err != nil {
		t.Fatal(err)
	}
	routes, err := compareRoutes(context.Background(), d, io.Discard, o, e, []string{"none", "vpn:down", "vpn:office"}, []string{"none", "www.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(from, ",") != ",ppp4" {
		t.Errorf("scanned from %q, want the default route and ppp4 once each", from)
	}
	if len(routes) != 6 || routes[0].via != "vpn:office" || routes[0].spoof != "www.example.com" || routes[0].good[0].Name != "104.16.0.1" {
		t.Errorf("ranked first: %+v of %d", routes[0], len(routes))
	}
	for _, r := range routes[1:] {
		if len(r.good) != 0 || r.err == nil {
			t.Errorf("%s %s: %d good, %v", r.via, r.spoof, len(r.good), r.err)
		}
	}
	var out bytes.Buffer
	printRoutes(&out, routes)
	if !strings.Contains(out.String(), "vpn:office") || !strings.Contains(out.String(), "not connected") {
		t.Errorf("table:\n%s", out.String())
	}
}

type routeDaemon struct{ scanDaemon }

func (d *routeDaemon) Test(ctx context.Context, req *emxv1.TestRequest, o ...grpc.CallOption) (*emxv1.TestReply, error) {
	d.latency = nil
	if req.Via == "vpn:office" && req.Spoof == "www.example.com" {
		d.latency = map[string]int32{"104.16.0.1": 90}
	}
	return d.scanDaemon.Test(ctx, req, o...)
}

func TestNoRouteEntries(t *testing.T) {
	if got := noRouteEntries(0); !strings.Contains(got, "no entries yet") {
		t.Error(got)
	}
	if got := noRouteEntries(5); strings.Contains(got, "no entries yet") || !strings.Contains(got, "5 entries here are masters") {
		t.Error(got)
	}
}
