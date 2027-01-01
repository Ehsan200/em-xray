package cfscan

import (
	"bytes"
	"context"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestParseListFormats(t *testing.T) {
	in := `# my list
104.16.0.0/30, 104.16.0.2
104.16.1.5-104.16.1.7   # a range
10.0.0.0/24
[
{   "ip": "172.64.0.9",   "timestamp": "1", "ports": [ {"port": 2087, "proto": "tcp", "status": "open", "reason": "syn-ack", "ttl": 52} ] },
{   "ip": "172.64.0.10",   "timestamp": "1", "ports": [ {"port": 443, "proto": "tcp", "status": "open"} ] }
{finished: 1}
]
`
	set, skipped, err := ParseList(strings.NewReader(in), 2087)
	if err != nil {
		t.Fatal(err)
	}
	if skipped != 256 {
		t.Errorf("skipped %d, want the 256 private addresses", skipped)
	}
	got := map[string]bool{}
	for _, a := range set.Pick(0) {
		got[a.String()] = true
	}
	want := []string{"104.16.0.0", "104.16.0.1", "104.16.0.2", "104.16.0.3", "104.16.1.5", "104.16.1.6", "104.16.1.7", "172.64.0.9"}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for _, w := range want {
		if !got[w] {
			t.Errorf("missing %s", w)
		}
	}
}

func TestParseListRefuses(t *testing.T) {
	for name, in := range map[string]string{
		"private only": "192.168.0.0/16\n10.1.2.3",
		"empty":        "# nothing\n",
		"junk":         "example.com",
		"ipv6":         "2606:4700::/32",
		"backwards":    "104.16.0.9-104.16.0.1",
		"internet":     "0.0.0.0/0",
	} {
		if _, _, err := ParseList(strings.NewReader(in), 443); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestPickSamplesEverySubnet(t *testing.T) {
	cf := Cloudflare()
	if n := cf.Len(); n < 1_400_000 || n > 1_600_000 {
		t.Fatalf("Cloudflare ranges hold %d addresses", n)
	}
	per := map[netip.Prefix]int{}
	seen := map[netip.Addr]bool{}
	for _, a := range cf.Pick(3) {
		if seen[a] {
			t.Fatalf("%s picked twice", a)
		}
		seen[a] = true
		p, _ := a.Prefix(24)
		per[p]++
	}
	if want := cf.Len() / 256; len(per) != want {
		t.Fatalf("%d subnets sampled, want %d", len(per), want)
	}
	for p, n := range per {
		if n != 3 {
			t.Fatalf("%s: %d addresses", p, n)
		}
	}
}

func listen(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

func loopback(t *testing.T) (lo, other string) {
	ifs, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	for _, ifc := range ifs {
		if ifc.Flags&net.FlagLoopback != 0 {
			lo = ifc.Name
		} else if addrs, _ := ifc.Addrs(); ifc.Flags&net.FlagUp != 0 && len(addrs) > 0 && other == "" {
			other = ifc.Name
		}
	}
	return lo, other
}

func TestScanFindsOpenAndHonorsInterface(t *testing.T) {
	port := listen(t)
	me := netip.MustParseAddr("127.0.0.1")
	lo, other := loopback(t)
	o := Options{Port: port, Timeout: 500 * time.Millisecond, Iface: lo}
	hits, err := Scan(context.Background(), []netip.Addr{me}, o)
	if err != nil || len(hits) != 1 || hits[0].Addr != me || hits[0].RTT <= 0 {
		t.Fatalf("via %s: %v, %v", lo, hits, err)
	}
	if other != "" {
		o.Iface = other
		if hits, err := Scan(context.Background(), []netip.Addr{me}, o); err == nil {
			t.Fatalf("loopback answered through %s: %v", other, hits)
		}
	}
	o.Iface = "nosuchif0"
	if _, err := Scan(context.Background(), []netip.Addr{me}, o); err == nil {
		t.Fatal("missing interface accepted")
	}
}

func TestScanKeepsRateAndStops(t *testing.T) {
	port := listen(t)
	addrs := make([]netip.Addr, 100)
	for i := range addrs {
		addrs[i] = netip.MustParseAddr("127.0.0.1")
	}
	start := time.Now()
	hits, err := Scan(context.Background(), addrs, Options{Port: port, Rate: 200})
	if err != nil || len(hits) != 100 {
		t.Fatalf("%d hits, %v", len(hits), err)
	}
	if d := time.Since(start); d < 400*time.Millisecond {
		t.Errorf("100 attempts at 200/s took %s", d)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	hits, err = Scan(ctx, addrs, Options{Port: port, Rate: 50})
	if err != nil || len(hits) == 0 || len(hits) == 100 {
		t.Fatalf("stopped early: %d hits, %v; want the partial result", len(hits), err)
	}
}

func TestSpreadAndJSONRoundTrip(t *testing.T) {
	var hits []Hit
	for i, s := range []string{"104.16.0.1", "104.16.0.2", "104.17.0.1", "104.18.0.1"} {
		hits = append(hits, Hit{netip.MustParseAddr(s), time.Duration(i+1) * time.Millisecond})
	}
	sp := Spread(hits, 3)
	if len(sp) != 3 || sp[1].Addr.String() != "104.17.0.1" || sp[2].Addr.String() != "104.18.0.1" {
		t.Errorf("spread: %v", sp)
	}
	if sp = Spread(hits, 9); len(sp) != 4 {
		t.Errorf("spread past the end: %v", sp)
	}
	var buf bytes.Buffer
	if err := WriteJSON(&buf, hits, 2087); err != nil {
		t.Fatal(err)
	}
	set, _, err := ParseList(&buf, 2087)
	if err != nil || set.Len() != 4 {
		t.Fatalf("read back %d addresses, %v", set.Len(), err)
	}
}
