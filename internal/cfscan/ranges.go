// Package cfscan finds Cloudflare edge addresses that answer from this box.
//
// Every Cloudflare edge address serves every proxied site, so an outbound
// fronted by Cloudflare works through any of them that isn't blocked or
// throttled on the way. The scan only says which ones accept a TCP connection;
// whether an address really carries an outbound is tested separately.
package cfscan

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/netip"
	"slices"
	"strings"
)

// cloudflareV4 is https://www.cloudflare.com/ips-v4 (checked 2027-01-01).
var cloudflareV4 = []string{
	"173.245.48.0/20", "103.21.244.0/22", "103.22.200.0/22", "103.31.4.0/22",
	"141.101.64.0/18", "108.162.192.0/18", "190.93.240.0/20", "188.114.96.0/20",
	"197.234.240.0/22", "198.41.128.0/17", "162.158.0.0/15", "104.16.0.0/13",
	"104.24.0.0/14", "172.64.0.0/13", "131.0.72.0/22",
}

// reservedV4 can never be a Cloudflare edge; such addresses are left out.
var reservedV4 = []string{
	"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16",
	"172.16.0.0/12", "192.168.0.0/16", "224.0.0.0/3",
}

// maxAddresses bounds a list; Cloudflare's own ranges are about 1.5 million.
const maxAddresses = 4 << 20

// span is an inclusive range of IPv4 addresses.
type span struct{ lo, hi uint32 }

func (s span) size() int { return int(s.hi-s.lo) + 1 }

// Set is a sorted list of disjoint IPv4 ranges.
type Set struct{ spans []span }

// Len is the number of addresses in the set.
func (s Set) Len() int {
	n := 0
	for _, sp := range s.spans {
		n += sp.size()
	}
	return n
}

// Cloudflare returns Cloudflare's published IPv4 ranges.
func Cloudflare() Set {
	return newSet(mustSpans(cloudflareV4))
}

func mustSpans(list []string) []span {
	out := make([]span, 0, len(list))
	for _, s := range list {
		sp, err := parseSpan(s)
		if err != nil {
			panic(err)
		}
		out = append(out, sp)
	}
	return out
}

// newSet sorts and merges spans.
func newSet(spans []span) Set {
	slices.SortFunc(spans, func(a, b span) int {
		switch {
		case a.lo < b.lo:
			return -1
		case a.lo > b.lo:
			return 1
		}
		return 0
	})
	var out []span
	for _, sp := range spans {
		// uint64 so a range ending at 255.255.255.255 doesn't wrap.
		if n := len(out); n > 0 && uint64(sp.lo) <= uint64(out[n-1].hi)+1 {
			out[n-1].hi = max(out[n-1].hi, sp.hi)
			continue
		}
		out = append(out, sp)
	}
	return Set{out}
}

// without returns the set minus the given spans.
func (s Set) without(cut []span) Set {
	out := slices.Clone(s.spans)
	for _, c := range cut {
		var next []span
		for _, sp := range out {
			if c.hi < sp.lo || c.lo > sp.hi {
				next = append(next, sp)
				continue
			}
			if sp.lo < c.lo {
				next = append(next, span{sp.lo, c.lo - 1})
			}
			if sp.hi > c.hi {
				next = append(next, span{c.hi + 1, sp.hi})
			}
		}
		out = next
	}
	return Set{out}
}

// ParseList reads addresses to scan, one or more per line: an IP, a CIDR, an
// A-B range (the formats `masscan -iL` takes), or masscan's own -oJ output, of
// which only hosts with port open are used. # starts a comment. Private and
// reserved addresses are dropped; skipped says how many.
func ParseList(r io.Reader, port int) (set Set, skipped int, err error) {
	var spans []span
	sc := bufio.NewScanner(r)
	sc.Buffer(nil, 1<<20)
	for n := 1; sc.Scan(); n++ {
		line, _, _ := strings.Cut(sc.Text(), "#")
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "{") {
			ip, ok := masscanHost(line, port)
			if !ok {
				continue
			}
			line = ip
		}
		for _, f := range strings.FieldsFunc(line, func(r rune) bool { return strings.ContainsRune(", \t[]", r) }) {
			sp, err := parseSpan(f)
			if err != nil {
				return Set{}, 0, fmt.Errorf("line %d: %w", n, err)
			}
			spans = append(spans, sp)
		}
	}
	if err := sc.Err(); err != nil {
		return Set{}, 0, err
	}
	all := newSet(spans)
	set = all.without(mustSpans(reservedV4))
	skipped = all.Len() - set.Len()
	switch n := set.Len(); {
	case n == 0 && skipped > 0:
		return Set{}, skipped, fmt.Errorf("all %d addresses are private or reserved; Cloudflare's edge is on public addresses", skipped)
	case n == 0:
		return Set{}, 0, fmt.Errorf("no addresses in the list")
	case n > maxAddresses:
		return Set{}, 0, fmt.Errorf("%d addresses is too many for a Cloudflare list (max %d)", n, maxAddresses)
	}
	return set, skipped, nil
}

// masscanHost reads one record of masscan -oJ, which writes a record per line.
// Anything else in such a file (e.g. {finished: 1}) is not a host.
func masscanHost(line string, port int) (string, bool) {
	var rec struct {
		IP    string `json:"ip"`
		Ports []struct {
			Port   int    `json:"port"`
			Status string `json:"status"`
		} `json:"ports"`
	}
	line = strings.TrimRight(line, ", ]\t")
	if json.Unmarshal([]byte(line), &rec) != nil || rec.IP == "" {
		return "", false
	}
	for _, p := range rec.Ports {
		if p.Port == port && (p.Status == "" || p.Status == "open") {
			return rec.IP, true
		}
	}
	return "", false
}

func parseSpan(s string) (span, error) {
	if a, b, ok := strings.Cut(s, "-"); ok {
		lo, err := parseV4(a)
		if err != nil {
			return span{}, err
		}
		hi, err := parseV4(b)
		if err != nil {
			return span{}, err
		}
		if hi < lo {
			return span{}, fmt.Errorf("range %q is backwards", s)
		}
		return span{lo, hi}, nil
	}
	if strings.Contains(s, "/") {
		p, err := netip.ParsePrefix(s)
		if err != nil || !p.Addr().Is4() {
			return span{}, fmt.Errorf("%q is not an IPv4 range", s)
		}
		lo := toU32(p.Masked().Addr())
		return span{lo, lo | uint32(uint64(1)<<(32-p.Bits())-1)}, nil
	}
	ip, err := parseV4(s)
	return span{ip, ip}, err
}

func parseV4(s string) (uint32, error) {
	a, err := netip.ParseAddr(s)
	if err != nil || !a.Is4() {
		return 0, fmt.Errorf("%q is not an IPv4 address", s)
	}
	return toU32(a), nil
}

func toU32(a netip.Addr) uint32 {
	b := a.As4()
	return uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
}

func toAddr(v uint32) netip.Addr {
	return netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)})
}

// Pick returns the addresses to scan, in random order so no network sees a
// burst: up to perSubnet random ones of each /24, or all of them when
// perSubnet is 0. Neighbours in a /24 share a route and mostly behave alike.
func (s Set) Pick(perSubnet int) []netip.Addr {
	var out []netip.Addr
	var subnet []uint32 // the set's addresses in the current /24
	flush := func() {
		if perSubnet > 0 && len(subnet) > perSubnet {
			for i := range perSubnet {
				j := i + rand.IntN(len(subnet)-i)
				subnet[i], subnet[j] = subnet[j], subnet[i]
			}
			subnet = subnet[:perSubnet]
		}
		for _, v := range subnet {
			out = append(out, toAddr(v))
		}
		subnet = subnet[:0]
	}
	for _, sp := range s.spans {
		for v := uint64(sp.lo); v <= uint64(sp.hi); v++ {
			if len(subnet) > 0 && subnet[0]>>8 != uint32(v)>>8 {
				flush()
			}
			subnet = append(subnet, uint32(v))
		}
	}
	flush()
	rand.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
	return out
}
