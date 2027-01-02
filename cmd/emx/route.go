package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"text/tabwriter"

	emxv1 "github.com/ehsan200/em-xray/api/emxv1"
	"github.com/ehsan200/em-xray/internal/cfscan"
)

// A comparison repeats the scan for every route, so each is a light one: about
// 6,000 addresses in 3 seconds, then one batch of requests. `emx scan` digs
// deeper on a single route.
const (
	comparePerSubnet = 1
	compareTest      = 63 // with the current address, what is tested at once
)

// route is one way to run an entry: where its traffic leaves, the fake SNI
// shown, and how its addresses did that way.
type route struct {
	via   string // vpn:NAME | iface:NAME | none
	spoof string // setting as for EntrySetSpoof, or none
	good  []*emxv1.TestResult
	tried int
	err   error
}

// compareRoutes tests every combination of ways out and fake SNIs. The same
// addresses are scanned from each way out, so the results compare. What fails
// is recorded in its route: one dead VPN shouldn't cost the others' results.
func compareRoutes(ctx context.Context, cl emxv1.DaemonClient, errOut io.Writer, o scanOpts, e scanTarget, vias, spoofs []string) ([]route, error) {
	addrs, err := scanList(&o, errOut)
	if err != nil {
		return nil, err
	}
	var routes []route
	for _, via := range vias {
		o.via = via
		var hits []cfscan.Hit
		var err error
		if e.fixed == nil {
			hits, err = scanFrom(ctx, cl, errOut, o, addrs)
		}
		for _, fake := range spoofs {
			r := route{via: via, spoof: fake, err: err}
			if err == nil {
				o.spoof = fake
				var results []*emxv1.TestResult
				results, r.err = testHits(ctx, cl, errOut, o, e, hits)
				r.good, r.tried = finalists(ctx, cl, o, rankScan(results)), len(results)
				if r.err == nil && len(r.good) == 0 && len(results) > 0 {
					r.err = errors.New(results[0].Error)
				}
			}
			routes = append(routes, r)
		}
	}
	slices.SortStableFunc(routes, func(a, b route) int {
		switch {
		case len(a.good) == 0 || len(b.good) == 0:
			return len(b.good) - len(a.good)
		default:
			return int(a.good[0].LatencyMs - b.good[0].LatencyMs)
		}
	})
	return routes, nil
}

func (r route) label() string {
	if r.spoof != "none" {
		return viaLabel(r.via) + " + fake SNI"
	}
	return viaLabel(r.via)
}

func printRoutes(out io.Writer, routes []route) {
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "\nROUTE\tFAKE SNI\tWORKING\tBEST ADDRESS\tTIME")
	for _, r := range routes {
		fake := spoofLabel(r.spoof)
		if len(r.good) == 0 {
			fmt.Fprintf(tw, "%s\t%s\tnone\t%v\t\n", viaLabel(r.via), fake, r.err)
			continue
		}
		fmt.Fprintf(tw, "%s\t%s\t%d of %d\t%s\t%s\n", viaLabel(r.via), fake, len(r.good), r.tried, r.good[0].Name, latencyText(r.good[0].LatencyMs))
	}
	tw.Flush()
	fmt.Fprintln(out)
}

// bestRoute is the guided flow: choose an entry, the ways out to compare and a
// fake SNI, test them all, and switch the entry to one. e nil asks for the
// entry; ways are checked to begin with.
func (s *menuSession) bestRoute(e *emxv1.EntryInfo, ways ...string) {
	if e == nil {
		if e = s.pickEntry(); e == nil {
			return
		}
	}
	vias, ok := s.pickWays("Which ways out should be compared?", []string{e.Via}, func(via string, connected bool) bool {
		return connected || slices.Contains(ways, via)
	})
	if !ok {
		return
	}
	spoofs, ok := pickSpoofs(e)
	if !ok {
		return
	}
	ctx := context.Background()
	o := scanOpts{entryID: e.Id, perSubnet: comparePerSubnet, rate: cfscan.DefaultRate, test: compareTest}
	t, err := scanEntry(ctx, s.c, &o)
	if err != nil {
		notify("error: %v", err)
		return
	}
	if t.fixed != nil {
		notify("not behind Cloudflare, so only its own address is tested")
	}
	routes, err := compareRoutes(ctx, s.c, os.Stderr, o, t, vias, spoofs)
	if err != nil {
		notify("error: %v", err)
		return
	}
	printRoutes(os.Stdout, routes)

	type choice struct {
		r    route
		addr string
	}
	var choices []choice
	var items []selectItem
	// The best of every route first, then the runners-up of the best one.
	for _, r := range routes {
		if len(r.good) > 0 {
			choices = append(choices, choice{r, r.good[0].Name})
			items = append(items, selectItem{r.good[0].Name, latencyText(r.good[0].LatencyMs) + " · " + r.label()})
		}
	}
	if len(choices) == 0 {
		notify("nothing works for %s on these routes; it is left as it was", e.Name)
		return
	}
	best := routes[0]
	for _, g := range best.good[1:min(len(best.good), scanFinalists)] {
		choices = append(choices, choice{best, g.Name})
		items = append(items, selectItem{g.Name, latencyText(g.LatencyMs) + " · " + best.label()})
	}
	items = append(items, selectItem{"Keep as it is", fmt.Sprintf("%s · %s · fake SNI %s", t.addr, viaLabel(e.Via), spoofLabel(e.Spoof))})
	i, ok := runSelect("Switch "+e.Name+" to", items)
	if !ok || i == len(choices) {
		return
	}
	sctx, cancel := call()
	defer cancel()
	c := choices[i]
	if err := setEntryAddress(sctx, s.c, os.Stdout, e.Id, c.addr, c.r.via, c.r.spoof); err != nil {
		notify("error: %v", err)
	}
}

// pickEntry asks for an entry this server dials itself.
func (s *menuSession) pickEntry() *emxv1.EntryInfo {
	ctx, cancel := call()
	reply, err := s.c.EntryList(ctx, &emxv1.Empty{})
	cancel()
	if err != nil {
		notify("error: %v", err)
		return nil
	}
	var entries []*emxv1.EntryInfo
	var items []selectItem
	for _, e := range reply.Entries {
		if !e.IsMaster {
			entries = append(entries, e)
			items = append(items, selectItem{e.Name, "now by " + viaLabel(e.Via)})
		}
	}
	if len(entries) == 0 {
		notify("%s", noRouteEntries(len(reply.Entries)))
		return nil
	}
	i, ok := runSelect("Which entry?", append(items, selectItem{"← Back", ""}))
	if !ok || i == len(entries) {
		return nil
	}
	return entries[i]
}

// noRouteEntries explains why there is no entry to choose, given how many
// masters there are.
func noRouteEntries(masters int) string {
	if masters == 0 {
		return "no entries yet: add one under Entries"
	}
	return fmt.Sprintf("all %d entries here are masters: their pool's nodes dial the server, not this box, so there is no route to compare", masters)
}

// tunnelRe matches interfaces that are usually VPN tunnels.
var tunnelRe = regexp.MustCompile(`^(ppp|tun|tap|wg|utun|ipsec|vti|xfrm|nordlynx|proton)`)

// pickWays asks which ways out to use and connects the VPNs among them. own
// are the ones in use now, checked to begin with; check, if not nil, says
// which others are. Without anything to choose from it doesn't ask.
func (s *menuSession) pickWays(title string, own []string, check func(via string, connected bool) bool) ([]string, bool) {
	ctx, cancel := call()
	defer cancel()
	reply, err := s.c.VpnList(ctx, &emxv1.Empty{})
	if err != nil {
		notify("error: %v", err)
		return nil, false
	}
	vias := []string{"none"}
	items := []selectItem{{"Default route", "this server's normal connection"}}
	vpns := map[string]*emxv1.VpnInfo{}
	managed := map[string]bool{}
	for _, v := range reply.Vpns {
		via := "vpn:" + v.Name
		vpns[via], managed[v.Iface] = v, true
		vias = append(vias, via)
		desc := vpnState(v)
		if v.State != "connected" {
			desc += " · will be connected"
		}
		items = append(items, selectItem{"VPN " + v.Name, desc})
	}
	for _, via := range own {
		if via != "" && !slices.Contains(vias, via) {
			vias = append(vias, via)
			items = append(items, selectItem{via, "in use now"})
		}
	}
	// Tunnels emx doesn't manage work just as well, as interfaces.
	if ifs, err := s.c.Interfaces(ctx, &emxv1.Empty{}); err == nil {
		for _, ifc := range ifs.Interfaces {
			via := "iface:" + ifc.Name
			if ifc.Up && tunnelRe.MatchString(ifc.Name) && !managed[ifc.Name] && !slices.Contains(vias, via) {
				vias = append(vias, via)
				items = append(items, selectItem{"Interface " + ifc.Name, strings.Join(append([]string{"a tunnel emx doesn't manage"}, ifc.Addrs...), " · ")})
			}
		}
	}
	if len(vias) == 1 {
		return vias, true
	}
	on := make([]bool, len(vias))
	for i, via := range vias {
		v := vpns[via]
		on[i] = slices.Contains(own, via) || via == "none" && slices.Contains(own, "") ||
			check != nil && check(via, v != nil && v.State == "connected")
	}
	on, ok := runMultiSelect(title, items, on)
	if !ok {
		return nil, false
	}
	var out []string
	for i, via := range vias {
		if !on[i] {
			continue
		}
		if v := vpns[via]; v != nil && v.State != "connected" && !s.vpnControl(&emxv1.VpnControlRequest{Name: v.Name, Action: "start"}) {
			continue
		}
		out = append(out, via)
	}
	if len(out) == 0 {
		notify("no way out chosen, or none could be connected")
	}
	return out, len(out) > 0
}

// pickSpoofs asks which fake SNI settings to compare.
func pickSpoofs(e *emxv1.EntryInfo) ([]string, bool) {
	fake := e.Spoof
	items := []selectItem{{"No fake SNI", ""}, {"Compare with and without", "shows the network an allowed domain first"}, {"← Back", ""}}
	if fake != "" {
		items[1].desc = "now " + fake
	}
	i, ok := runSelect("Try a fake SNI?", items)
	if !ok || i == 2 {
		return nil, false
	}
	if i == 0 {
		return []string{"none"}, true
	}
	if fake == "" {
		fake = "www.speedtest.net"
	}
	fake, ok = runInput("A domain this network allows", fake)
	if !ok {
		return nil, false
	}
	return []string{"none", fake}, true
}
