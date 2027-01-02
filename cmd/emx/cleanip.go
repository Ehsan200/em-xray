package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	emxv1 "github.com/ehsan200/em-xray/api/emxv1"
	"github.com/ehsan200/em-xray/core/xray"
	"github.com/ehsan200/em-xray/internal/cfscan"
	"github.com/ehsan200/em-xray/internal/paths"
)

// The TUI's way to put a working Cloudflare address on one or more entries:
// find some (scan, typed in, or saved from before), test them through the
// entries themselves, choose one.

const (
	cleanBatch    = 63  // tested at once; the daemon runs 64 in parallel
	cleanOffered  = 15  // addresses offered to choose from
	cleanCompared = 12  // addresses tried through the other entries
	cleanKept     = 100 // addresses saved per way out
	// Up to this many typed addresses are tested without connecting first.
	cleanSkipScan = 2 * cleanBatch
)

// cleanDepth is how hard to look.
type cleanDepth struct {
	perSubnet int  // addresses per /24 to connect to
	want      int  // stop testing once this many carry traffic
	test      int  // at most this many tested
	download  bool // test with 64 KB, which throttled addresses fail
}

var (
	cleanQuick    = cleanDepth{perSubnet: 1, want: 10, test: 4 * cleanBatch}
	cleanThorough = cleanDepth{perSubnet: 3, want: 20, test: 8 * cleanBatch, download: true}
)

// cleanTarget is an entry whose address can be changed.
type cleanTarget struct {
	id   uint32
	name string
	addr string // its address now
	via  string // its way out now
	o    scanOpts
}

// cleanAddr is an address, the way out it was reached by and the entries that
// worked through it.
type cleanAddr struct {
	addr string
	via  string
	ms   map[uint32]int32 // entry id → latency
}

// worst is the latency of the entry it serves slowest.
func (a cleanAddr) worst() int32 {
	var w int32
	for _, ms := range a.ms {
		w = max(w, ms)
	}
	return w
}

// cleanSource is where the addresses to test come from.
type cleanSource struct {
	depth cleanDepth
	names []string     // tested as they are
	ips   []netip.Addr // connected to first
	saved bool         // instead: what worked before by each way out
	typed bool
	rate  int
	out   string // file for everything that answers, "" => none
}

// cleanIPs is the whole flow. e nil asks which entries.
func (s *menuSession) cleanIPs(e *emxv1.EntryInfo) {
	if e != nil && e.IsMaster {
		s.masterAddress(e)
		return
	}
	targets := s.cleanTargets(e)
	if len(targets) == 0 {
		return
	}
	var own []string
	for _, t := range targets {
		own = append(own, t.via)
	}
	ways, ok := s.pickWays("Through which ways out? Each is scanned and tested", own, nil)
	if !ok {
		return
	}
	src, ok := s.askSource(targets, ways)
	if !ok {
		return
	}

	var good []cleanAddr
	for _, way := range ways {
		found, tried, why := s.cleanBy(targets, way, src, len(ways) > 1)
		if len(found) > 0 {
			saveClean(way, found)
			good = append(good, found...)
		}
		if tried > 0 && (len(found) == 0 || len(ways) > 1) {
			if len(found) == 0 {
				notify("via %s: none carried %s (%s)", viaLabel(way), targets[0].name, why)
			} else {
				notify("via %s: %d work, best %s", viaLabel(way), len(found), latencyText(found[0].ms[targets[0].id]))
			}
		}
	}
	switch {
	case len(good) > 0:
		s.chooseClean(targets, good, len(ways))
	case src.typed && len(src.names) > 0 && len(src.names) <= cleanOffered && len(ways) == 1:
		s.useAnyway(targets, src.names, ways[0])
	}
}

// cleanBy finds the addresses that carry targets by one way out.
func (s *menuSession) cleanBy(targets []cleanTarget, way string, src cleanSource, several bool) (good []cleanAddr, tried int, why string) {
	targets = slices.Clone(targets)
	for i := range targets {
		targets[i].o.via = way
	}
	main := targets[0]
	main.o.rate = cmp.Or(src.rate, main.o.rate)
	main.o.out = wayFile(src.out, way, several)
	addrs, d := src.names, src.depth
	if src.saved {
		addrs = loadClean().ByVia[wayKey(way)].Addrs
		d.want = len(addrs)
	}
	if len(src.ips) > 0 {
		hits := s.connect(main, src.ips)
		addrs = append(slices.Clone(addrs), quickest(hits, d.test)...)
	}
	if len(addrs) == 0 {
		return nil, 0, ""
	}
	good, why = s.testStage(targets, addrs, d)
	return good, len(addrs), why
}

// askSource asks where the addresses come from.
func (s *menuSession) askSource(targets []cleanTarget, ways []string) (cleanSource, bool) {
	items := []selectItem{
		{"Quick scan", "about 20 seconds: finds addresses that work from here"},
		{"Thorough scan", "a minute or more: tries more, and leaves out throttled ones (64 KB each)"},
		{"Full scan", "every address, like masscan: your list or all of Cloudflare, at the rate you set"},
		{"Enter addresses", "type or paste IPs, ranges or domains"},
		{"From a file", "your list of IPs and ranges, or a masscan -oJ result"},
	}
	n := 0
	for _, way := range ways {
		n += len(loadClean().ByVia[wayKey(way)].Addrs)
	}
	if n > 0 {
		items = append(items, selectItem{"Saved addresses", fmt.Sprintf("test the %d that worked before", n)})
	}
	title := "Cloudflare address for " + targetNames(targets)
	if len(targets) == 1 {
		title += " (now " + targets[0].addr + ")"
	}
	i, ok := runSelect(title, append(items, selectItem{"← Back", ""}))
	if !ok || i == len(items) {
		return cleanSource{}, false
	}

	o := targets[0].o
	src := cleanSource{depth: cleanQuick}
	src.depth.test = cleanThorough.test
	switch i {
	case 0, 1:
		if src.depth = cleanQuick; i == 1 {
			src.depth = cleanThorough
		}
		src.ips = cfscan.Cloudflare().Pick(src.depth.perSubnet)
	case 2:
		if o, ok = askFullScan(o); !ok {
			return src, false
		}
		src.rate, src.out = o.rate, o.out
		src.ips, ok = readList(o)
		return src, ok
	case 3:
		in, ok := runInput("Addresses (separate with spaces)", "")
		if !ok || in == "" {
			return src, false
		}
		ips, names, err := parseAddresses(in, o.port)
		if err != nil {
			notify("error: %v", err)
			return src, false
		}
		src.typed, src.names, src.ips = true, names, ips
		if len(ips)+len(names) <= cleanSkipScan {
			src.names, src.ips = append(names, addrStrings(ips)...), nil
			src.depth.want = len(src.names)
		}
	case 4:
		if o.ips, ok = askList(false); !ok {
			return src, false
		}
		o.perSubnet = -1
		src.ips, ok = readList(o)
		return src, ok
	case 5:
		src.saved = true
	}
	return src, true
}

// readList reads the addresses o asks for.
func readList(o scanOpts) ([]netip.Addr, bool) {
	list, err := scanList(&o, os.Stderr)
	if err != nil {
		notify("error: %v (of a masscan result, only hosts with port %d open are used)", err, o.port)
		return nil, false
	}
	return list, true
}

// wayKey is a way out as the saved addresses are filed by.
func wayKey(way string) string {
	if way == "none" {
		return ""
	}
	return way
}

// wayFile is where the scan by one of several ways out is saved.
func wayFile(out, way string, several bool) string {
	if out == "" || !several || wayKey(way) == "" {
		return out
	}
	_, name, _ := strings.Cut(way, ":")
	ext := filepath.Ext(out)
	return strings.TrimSuffix(out, ext) + "-" + strings.ReplaceAll(name, string(filepath.Separator), "_") + ext
}

// cleanTargets returns the entries to work on, e alone or asked for.
func (s *menuSession) cleanTargets(e *emxv1.EntryInfo) []cleanTarget {
	var entries []*emxv1.EntryInfo
	if e != nil {
		entries = []*emxv1.EntryInfo{e}
	} else {
		ctx, cancel := call()
		reply, err := s.c.EntryList(ctx, &emxv1.Empty{})
		cancel()
		if err != nil {
			notify("error: %v", err)
			return nil
		}
		entries = reply.Entries
	}
	var targets []cleanTarget
	var refused []error
	for _, e := range entries {
		t, err := s.cleanTarget(e.Id)
		if err != nil {
			refused = append(refused, err)
			continue
		}
		targets = append(targets, t)
	}
	switch {
	case len(targets) == 0 && e != nil:
		notify("%v", refused[0])
		return nil
	case len(targets) == 0:
		notify("no entry here can take another Cloudflare address")
		for _, err := range refused {
			notify("  %v", err)
		}
		return nil
	case len(targets) == 1:
		return targets
	}

	items := make([]selectItem, len(targets))
	for i, t := range targets {
		items[i] = selectItem{t.name, fmt.Sprintf("now %s, port %d", t.addr, t.o.port)}
		if t.o.via != "" {
			items[i].desc += " by " + t.o.via
		}
	}
	title := "Which entries need a Cloudflare address?"
	if len(refused) > 0 {
		title += fmt.Sprintf(" (%d others can't change theirs)", len(refused))
	}
	on, ok := runMultiSelect(title, items, nil)
	if !ok {
		return nil
	}
	var picked []cleanTarget
	for i, t := range targets {
		if on[i] {
			picked = append(picked, t)
		}
	}
	if len(picked) == 0 {
		notify("nothing chosen: tick entries with space, then press enter")
	}
	return picked
}

func (s *menuSession) cleanTarget(id uint32) (cleanTarget, error) {
	o := scanOpts{entryID: id, rate: cfscan.DefaultRate}
	t, err := scanEntry(context.Background(), s.c, &o)
	if err == nil {
		err = t.fixed
	}
	return cleanTarget{id: id, name: t.name, addr: t.addr, via: cmp.Or(o.via, "none"), o: o}, err
}

// quickest returns the n quickest to answer, spread over subnets.
func quickest(hits []cfscan.Hit, n int) []string {
	var out []string
	for _, h := range cfscan.Spread(hits, n) {
		out = append(out, h.Addr.String())
	}
	return out
}

// connect connects to addrs the way t leaves, saves what answered to t.o.out
// if set, and returns it.
func (s *menuSession) connect(t cleanTarget, addrs []netip.Addr) []cfscan.Hit {
	iface, err := viaIface(context.Background(), s.c, t.o.via)
	if err != nil {
		notify("error: %v", err)
		return nil
	}
	var hits []cfscan.Hit
	runProgress(fmt.Sprintf("Connecting to %d addresses on port %d via %s", len(addrs), t.o.port, viaLabel(t.o.via)),
		func(ctx context.Context, say func(string)) {
			start := time.Now()
			hits, err = cfScan(ctx, addrs, cfscan.Options{
				Port: t.o.port, Rate: t.o.rate, Iface: iface,
				Progress: func(done, open int) { say(connectLine(done, len(addrs), open, time.Since(start))) },
			})
		})
	switch {
	case err != nil:
		notify("error: %v", err)
		return nil
	case len(hits) == 0:
		notify("stopped before any address answered")
		return nil
	}
	notify("%d addresses answer", len(hits))
	if t.o.out != "" {
		if err := writeHits(t.o.out, hits, t.o.port); err != nil {
			notify("could not save them: %v", err)
		} else {
			notify("saved to %s", t.o.out)
		}
	}
	return hits
}

func connectLine(done, total, open int, took time.Duration) string {
	line := fmt.Sprintf("%d of %d tried (%d%%) · %d answer", done, total, done*100/max(total, 1), open)
	// The first moments say nothing about the speed.
	if left := time.Duration(float64(took) / float64(max(done, 1)) * float64(total-done)); took > 3*time.Second && left > 2*time.Second {
		line += fmt.Sprintf(" · %s left", left.Round(time.Second))
	}
	return line
}

// fullScan is what a full scan was last asked to do, offered again next time.
type fullScan struct {
	Port int    `json:"port,omitempty"` // of a scan without an entry
	Rate int    `json:"rate,omitempty"`
	Out  string `json:"out,omitempty"`
}

const (
	fullScanRate = 7000
	fullScanPort = 2087
	fullScanOut  = "cf_clean.json"
)

// askFullScan fills o in for a full scan: which list, how fast, where to. It
// asks for the port too if o has none.
func askFullScan(o scanOpts) (scanOpts, bool) {
	st := loadClean()
	last := st.Full
	if o.port == 0 {
		port, ok := askNumber("Port", cmp.Or(last.Port, fullScanPort), 65535)
		if !ok {
			return o, false
		}
		o.port, last.Port = port, port
	}
	list, ok := askList(true)
	if !ok {
		return o, false
	}
	st = loadClean() // askList remembers its choice there
	rate, ok := askNumber("Connections per second", cmp.Or(last.Rate, fullScanRate), cfscan.MaxRate)
	if !ok {
		return o, false
	}
	out, ok := runInput("Save what answers to", cmp.Or(last.Out, fullScanOut))
	if !ok {
		return o, false
	}
	if out, err := filepath.Abs(out); err == nil {
		o.out = out
	}
	o.ips, o.rate, o.perSubnet = list, rate, 0
	last.Rate, last.Out = rate, o.out
	st.Full = last
	storeClean(st)
	return o, true
}

func askNumber(label string, def, most int) (int, bool) {
	for {
		in, ok := runInput(fmt.Sprintf("%s (1 to %d)", label, most), strconv.Itoa(def))
		if !ok {
			return 0, false
		}
		if n, err := strconv.Atoi(in); err == nil && n >= 1 && n <= most {
			return n, true
		}
		notify("%q is not a number from 1 to %d", in, most)
	}
}

// portScan is a full scan without an entry: only who answers on a port.
func (s *menuSession) portScan() {
	ways, ok := s.pickWays("Through which ways out? Each is scanned", []string{"none"}, nil)
	if !ok {
		return
	}
	o, ok := askFullScan(scanOpts{})
	if !ok {
		return
	}
	list, ok := readList(o)
	if !ok {
		return
	}
	for _, way := range ways {
		t := cleanTarget{o: o}
		t.o.via, t.o.out = way, wayFile(o.out, way, len(ways) > 1)
		hits := s.connect(t, list)
		if len(hits) == 0 {
			continue
		}
		fmt.Printf("\nquickest to answer via %s:\n", viaLabel(way))
		for _, h := range cfscan.Spread(hits, cleanOffered) {
			fmt.Printf("  %-15s  %s\n", h.Addr, latencyText(max(1, int32(h.RTT.Milliseconds()))))
		}
		fmt.Println()
	}
	notify("answering doesn't prove an address carries traffic: test them on an entry with “From a file”")
}

// cleanMenu is the main menu's way in.
func (s *menuSession) cleanMenu() {
	for {
		i, ok := runSelect("Cloudflare IPs", []selectItem{
			{"Put a working address on entries", "scan, or enter your own; tested through the entries first"},
			{"Scan a port", "like masscan: who answers, saved to a file"},
			{"← Back", ""},
		})
		switch {
		case !ok || i == 2:
			return
		case i == 0:
			s.cleanIPs(nil)
		case i == 1:
			s.portScan()
		}
	}
}

// testStage tests addrs through the first target, then the best of them
// through the others. why says what went wrong when none worked.
func (s *menuSession) testStage(targets []cleanTarget, addrs []string, d cleanDepth) (good []cleanAddr, why string) {
	runProgress("Testing them through "+targetNames(targets), func(ctx context.Context, say func(string)) {
		good, why = testClean(ctx, s.c, targets, addrs, d, say)
	})
	return good, why
}

func testClean(ctx context.Context, cl emxv1.DaemonClient, targets []cleanTarget, addrs []string, d cleanDepth, say func(string)) ([]cleanAddr, string) {
	main := targets[0]
	o := main.o
	o.download = d.download
	if !d.download {
		o.timeout = scanTestTimeout
	}
	total := min(len(addrs), d.test)
	var carried []*emxv1.TestResult
	errs := map[string]int{}
	// Batch by batch, so there is progress to see, it can be stopped with
	// what was found, and it ends once there is enough to choose from.
	for done := 0; done < total && len(carried) < d.want && ctx.Err() == nil; {
		batch := addrs[done:min(done+cleanBatch, total)]
		if done == 0 {
			say(fmt.Sprintf("testing the first %d of %d…", len(batch), total))
		}
		results, err := testAddrs(ctx, cl, o, batch)
		if err != nil {
			if ctx.Err() == nil {
				errs[err.Error()]++
			}
			break
		}
		done += len(batch)
		for _, r := range results {
			if r.Error != "" {
				errs[r.Error]++
			}
		}
		carried = rankScan(append(carried, results...))
		line := fmt.Sprintf("%d of %d tested · %d work", done, total, len(carried))
		if len(carried) > 0 {
			line += " · best " + latencyText(carried[0].LatencyMs)
		}
		say(line)
	}
	if len(carried) == 0 {
		return nil, commonError(errs)
	}
	if ctx.Err() == nil && len(carried) > 1 {
		say("measuring the best again…")
		carried = finalists(ctx, cl, o, carried)
	}

	good := make([]cleanAddr, len(carried))
	for i, r := range carried {
		good[i] = cleanAddr{r.Name, o.via, map[uint32]int32{main.id: r.LatencyMs}}
	}
	if len(targets) == 1 {
		return good, ""
	}
	good = good[:min(len(good), cleanCompared)]
	best := make([]string, len(good))
	for i, a := range good {
		best[i] = a.addr
	}
	for _, t := range targets[1:] {
		if ctx.Err() != nil {
			break
		}
		say(fmt.Sprintf("trying the best %d through %s…", len(best), t.name))
		to := t.o
		to.download, to.timeout = o.download, o.timeout
		results, err := testAddrs(ctx, cl, to, best)
		if err != nil {
			continue // shown as not working with t
		}
		for _, r := range results {
			if i := slices.Index(best, r.Name); i >= 0 && r.Error == "" {
				good[i].ms[t.id] = r.LatencyMs
			}
		}
	}
	slices.SortStableFunc(good, func(a, b cleanAddr) int {
		return cmp.Or(len(b.ms)-len(a.ms), int(a.worst()-b.worst()))
	})
	return good, ""
}

func testAddrs(ctx context.Context, cl emxv1.DaemonClient, o scanOpts, addrs []string) ([]*emxv1.TestResult, error) {
	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()
	reply, err := cl.Test(ctx, &emxv1.TestRequest{
		Kind: "entry", Id: o.entryID, Addresses: addrs, Via: o.via, TimeoutSec: int32(o.timeout), Download: o.download,
	})
	if err != nil {
		return nil, err
	}
	return reply.Results, nil
}

func commonError(errs map[string]int) string {
	msg, n := "stopped before any worked", 0
	for m, c := range errs {
		if c > n || c == n && m < msg {
			msg, n = m, c
		}
	}
	return msg
}

// chooseClean offers what worked and applies the choice to every entry it
// worked with.
func (s *menuSession) chooseClean(targets []cleanTarget, good []cleanAddr, ways int) {
	good = offer(good, ways)
	width := 0
	for _, a := range good {
		width = max(width, len(a.addr))
	}
	items := make([]selectItem, 0, len(good)+1)
	for _, a := range good {
		items = append(items, selectItem{fmt.Sprintf("%-*s", width, a.addr), cleanDesc(targets, a, ways > 1)})
	}
	items = append(items, selectItem{"Change nothing", ""})
	i, ok := runSelect("Use which address for "+targetNames(targets)+"?", items)
	if !ok || i == len(good) {
		return
	}
	for _, t := range targets {
		if _, works := good[i].ms[t.id]; works {
			s.applyAddress(t, good[i].addr, good[i].via)
		} else {
			notify("%s left at %s: %s doesn't work with it", t.name, t.addr, good[i].addr)
		}
	}
}

// offer picks what to show: the best by every way out, so that one with many
// good addresses doesn't hide the others.
func offer(good []cleanAddr, ways int) []cleanAddr {
	each := max(cleanOffered/max(ways, 1), 3)
	n := map[string]int{}
	var out []cleanAddr
	for _, a := range good {
		if n[a.via]++; n[a.via] <= each {
			out = append(out, a)
		}
	}
	if ways > 1 {
		slices.SortStableFunc(out, func(a, b cleanAddr) int {
			return cmp.Or(len(b.ms)-len(a.ms), int(a.worst()-b.worst()))
		})
	}
	return out
}

func cleanDesc(targets []cleanTarget, a cleanAddr, showWay bool) string {
	desc := latencyText(a.worst())
	if showWay {
		desc += " · by " + viaLabel(a.via)
	}
	if len(targets) > 1 {
		if len(a.ms) == len(targets) {
			desc += fmt.Sprintf(" · works with all %d", len(targets))
		} else {
			var names []string
			for _, t := range targets {
				if _, ok := a.ms[t.id]; ok {
					names = append(names, t.name)
				}
			}
			desc += " · only " + strings.Join(names, ", ")
		}
	}
	var now []string
	for _, t := range targets {
		if t.addr == a.addr && wayKey(t.via) == wayKey(a.via) {
			now = append(now, t.name)
		}
	}
	switch {
	case len(now) == 1 && len(targets) == 1:
		desc += " · in use now"
	case len(now) > 0:
		desc += " · in use by " + strings.Join(now, ", ")
	}
	return desc
}

// applyAddress sets t's address and the way out it was found by; via "" leaves
// the way out alone.
func (s *menuSession) applyAddress(t cleanTarget, addr, via string) {
	moves := via != "" && wayKey(via) != wayKey(t.via)
	if t.addr == addr && !moves {
		notify("%s already uses %s", t.name, addr)
		return
	}
	ctx, cancel := call()
	defer cancel()
	if _, err := s.c.EntrySetAddress(ctx, &emxv1.EntryAddressRequest{Id: t.id, Address: addr, Via: via}); err != nil {
		notify("%s: error: %v", t.name, err)
		return
	}
	if moves {
		notify("%s now uses %s by %s (was %s by %s)", t.name, addr, viaLabel(via), t.addr, viaLabel(t.via))
		return
	}
	notify("%s now uses %s (was %s)", t.name, addr, t.addr)
}

// useAnyway sets a typed address that failed its test, if wanted: the entry's
// server may just be down.
func (s *menuSession) useAnyway(targets []cleanTarget, addrs []string, way string) {
	items := []selectItem{{"Change nothing", ""}}
	for _, a := range addrs {
		items = append(items, selectItem{"Use " + a + " anyway", "failed the test"})
	}
	if i, ok := runSelect("It didn't work. Set it all the same?", items); ok && i > 0 {
		for _, t := range targets {
			s.applyAddress(t, addrs[i-1], way)
		}
	}
}

// masterAddress sets a master's address as typed: its pool's nodes dial the
// server, so neither a scan nor a test from this box says anything about it.
func (s *menuSession) masterAddress(e *emxv1.EntryInfo) {
	ctx, cancel := call()
	defer cancel()
	cfg, err := s.c.EntryGetConfig(ctx, &emxv1.IdRequest{Id: e.Id})
	if err != nil {
		notify("error: %v", err)
		return
	}
	host, _, _ := xray.OutboundEndpoint(cfg.Json)
	if _, err := xray.WithEdgeAddress(cfg.Json, host); err != nil {
		notify("%s: %v", e.Name, err)
		return
	}
	notify("%s is a master: its pool's nodes dial the address, so it can't be tested from here", e.Name)
	in, ok := runInput("Cloudflare address", host)
	if !ok || in == "" {
		return
	}
	ips, names, err := parseAddresses(in, 1)
	if err == nil && len(ips)+len(names) != 1 {
		err = errors.New("give one address")
	}
	if err != nil {
		notify("error: %v", err)
		return
	}
	s.applyAddress(cleanTarget{id: e.Id, name: e.Name, addr: host}, in, "")
}

var hostnameRe = regexp.MustCompile(`^([A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?\.)+[A-Za-z][A-Za-z0-9-]*$`)

// parseAddresses reads typed addresses: IPs, CIDRs, A-B ranges, and names that
// resolve to Cloudflare. Long lists of ranges are sampled.
func parseAddresses(in string, port int) (ips []netip.Addr, names []string, err error) {
	var list []string
	for _, f := range strings.FieldsFunc(in, func(r rune) bool { return strings.ContainsRune(",; \t\r\n", r) }) {
		if a, err := netip.ParseAddr(f); hostnameRe.MatchString(f) || err == nil && a.Is6() && a.Zone() == "" {
			if !slices.Contains(names, f) {
				names = append(names, f)
			}
			continue
		}
		list = append(list, f)
	}
	if len(list) == 0 {
		if len(names) == 0 {
			err = errors.New("no addresses given")
		}
		return nil, names, err
	}
	set, skipped, err := cfscan.ParseList(strings.NewReader(strings.Join(list, " ")), port)
	if err != nil {
		return nil, nil, errors.New(strings.TrimPrefix(err.Error(), "line 1: "))
	}
	if skipped > 0 {
		notify("skipped %d private or reserved addresses", skipped)
	}
	per := 0
	if set.Len() > scanWholeList {
		per = defaultScanPerSubnet
	}
	return set.Pick(per), names, nil
}

func targetNames(targets []cleanTarget) string {
	if len(targets) > 3 {
		return fmt.Sprintf("%d entries", len(targets))
	}
	names := make([]string, len(targets))
	for i, t := range targets {
		names[i] = t.name
	}
	return strings.Join(names, ", ")
}

// savedClean is what worked through one way out, best first.
type savedClean struct {
	At    time.Time `json:"at"`
	Addrs []string  `json:"addrs"`
}

// cleanState is what the Cloudflare screens remember.
type cleanState struct {
	ByVia map[string]savedClean `json:"by_via"`
	Full  fullScan              `json:"full_scan"`
	Files []string              `json:"files,omitempty"` // lists used, latest first
}

// cleanFile is where that is kept (a var for tests).
var cleanFile = func() string { return filepath.Join(paths.Default().State, "clean-ips.json") }

// loadClean reads the state; having none is not an error.
func loadClean() cleanState {
	var st cleanState
	if b, err := os.ReadFile(cleanFile()); err == nil {
		_ = json.Unmarshal(b, &st)
	}
	if st.ByVia == nil {
		st.ByVia = map[string]savedClean{}
	}
	return st
}

// storeClean writes the state. Losing it costs little, so a failure is
// mentioned and no more.
func storeClean(st cleanState) {
	b, err := json.MarshalIndent(st, "", "  ")
	if err == nil {
		err = errors.Join(os.MkdirAll(filepath.Dir(cleanFile()), 0o700), os.WriteFile(cleanFile(), b, 0o600))
	}
	if err != nil {
		notify("could not remember this: %v", err)
	}
}

// saveClean puts good ahead of what was saved for via.
func saveClean(via string, good []cleanAddr) {
	via = wayKey(via)
	st := loadClean()
	var addrs []string
	for _, a := range good {
		addrs = append(addrs, a.addr)
	}
	for _, a := range st.ByVia[via].Addrs {
		if !slices.Contains(addrs, a) {
			addrs = append(addrs, a)
		}
	}
	st.ByVia[via] = savedClean{time.Now(), addrs[:min(len(addrs), cleanKept)]}
	storeClean(st)
}
