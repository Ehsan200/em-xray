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
	o    scanOpts
}

// cleanAddr is an address and the entries that worked through it.
type cleanAddr struct {
	addr string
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
	saved := loadClean().ByVia[targets[0].o.via]
	items := []selectItem{
		{"Quick scan", "about 20 seconds: finds addresses that work from here"},
		{"Thorough scan", "a minute or more: tries more, and leaves out throttled ones (64 KB each)"},
		{"Full scan", "every address, like masscan: your list or all of Cloudflare, at the rate you set"},
		{"Enter addresses", "one or several IPs, ranges or domains you have"},
		{"From a file", "a masscan -oJ result, or a list of IPs and ranges"},
	}
	if len(saved.Addrs) > 0 {
		items = append(items, selectItem{"Saved addresses", fmt.Sprintf("test the %d that worked %s ago", len(saved.Addrs), ago(time.Since(saved.At)))})
	}
	title := "Cloudflare address for " + targetNames(targets)
	if len(targets) == 1 {
		title += " (now " + targets[0].addr + ")"
	}
	i, ok := runSelect(title, append(items, selectItem{"← Back", ""}))
	if !ok || i == len(items) {
		return
	}

	depth, main := cleanQuick, targets[0]
	var addrs []string
	typed := false
	switch i {
	case 0, 1:
		if i == 1 {
			depth = cleanThorough
		}
		addrs = s.connectStage(main, cfscan.Cloudflare().Pick(depth.perSubnet), depth.test)
	case 2:
		o, ok := askFullScan(main.o)
		if !ok {
			return
		}
		depth.test = cleanThorough.test
		main.o = o
		addrs = s.fullStage(main, depth.test)
	case 3:
		in, ok := runInput("Addresses (separate with spaces)", "")
		if !ok || in == "" {
			return
		}
		ips, names, err := parseAddresses(in, main.o.port)
		if err != nil {
			notify("error: %v", err)
			return
		}
		typed = true
		if len(ips)+len(names) > cleanSkipScan {
			addrs = append(names, s.connectStage(main, ips, depth.test)...)
		} else {
			addrs = names
			for _, a := range ips {
				addrs = append(addrs, a.String())
			}
			depth.want = len(addrs)
		}
	case 4:
		o := main.o
		if o.ips, ok = runInput("File", loadClean().Full.Out); !ok || o.ips == "" {
			return
		}
		o.perSubnet = -1
		list, err := scanList(&o, os.Stderr)
		if err != nil {
			notify("error: %v (of a masscan result, only hosts with port %d open are used)", err, o.port)
			return
		}
		depth.test = cleanThorough.test
		addrs = s.connectStage(main, list, depth.test)
	case 5:
		addrs, depth.want = saved.Addrs, len(saved.Addrs)
	}
	if len(addrs) == 0 {
		return
	}

	good, why := s.testStage(targets, addrs, depth)
	if len(good) == 0 {
		notify("none of them carried %s (%s)", main.name, why)
		if typed && len(addrs) <= cleanOffered {
			s.useAnyway(targets, addrs)
		}
		return
	}
	saveClean(main.o.via, good)
	s.chooseClean(targets, good)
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
	return cleanTarget{id: id, name: t.name, addr: t.addr, o: o}, err
}

// connectStage connects to addrs the way t leaves and returns the n quickest
// to answer.
func (s *menuSession) connectStage(t cleanTarget, addrs []netip.Addr, n int) []string {
	return quickest(s.connect(t, addrs), n)
}

func quickest(hits []cfscan.Hit, n int) []string {
	var out []string
	for _, h := range cfscan.Spread(hits, n) {
		out = append(out, h.Addr.String())
	}
	return out
}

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
	List string `json:"list,omitempty"` // file; "" => Cloudflare's ranges
	Rate int    `json:"rate,omitempty"`
	Out  string `json:"out,omitempty"`
}

const (
	fullScanRate  = 7000
	fullScanPort  = 2087
	fullScanOut   = "cf_clean.json"
	allCloudflare = "all of Cloudflare"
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
	list, ok := runInput(`File of IPs and ranges, or "all" for all of Cloudflare`, cmp.Or(last.List, allCloudflare))
	if !ok {
		return o, false
	}
	if list == "all" || list == allCloudflare {
		list = ""
	}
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
	if list != "" {
		if abs, err := filepath.Abs(list); err == nil {
			list = abs
		}
	}
	o.ips, o.rate, o.perSubnet = list, rate, 0
	last.List, last.Rate, last.Out = list, rate, o.out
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

// fullStage scans every address of t's list, saves what answered and returns
// the n quickest.
func (s *menuSession) fullStage(t cleanTarget, n int) []string {
	return quickest(s.fullConnect(t), n)
}

func (s *menuSession) fullConnect(t cleanTarget) []cfscan.Hit {
	list, err := scanList(&t.o, os.Stderr)
	if err != nil {
		notify("error: %v", err)
		return nil
	}
	hits := s.connect(t, list)
	if len(hits) == 0 {
		return nil
	}
	if err := writeHits(t.o.out, hits, t.o.port); err != nil {
		notify("could not save them: %v", err)
	} else {
		notify("saved to %s", t.o.out)
	}
	return hits
}

// portScan is a full scan without an entry: only who answers on a port.
func (s *menuSession) portScan() {
	o, ok := askFullScan(scanOpts{})
	if !ok {
		return
	}
	hits := s.fullConnect(cleanTarget{o: o})
	if len(hits) == 0 {
		return
	}
	fmt.Println("\nquickest to answer:")
	for _, h := range cfscan.Spread(hits, cleanOffered) {
		fmt.Printf("  %-15s  %s\n", h.Addr, latencyText(max(1, int32(h.RTT.Milliseconds()))))
	}
	fmt.Println()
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
		good[i] = cleanAddr{r.Name, map[uint32]int32{main.id: r.LatencyMs}}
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
func (s *menuSession) chooseClean(targets []cleanTarget, good []cleanAddr) {
	good = good[:min(len(good), cleanOffered)]
	width := 0
	for _, a := range good {
		width = max(width, len(a.addr))
	}
	items := make([]selectItem, 0, len(good)+1)
	for _, a := range good {
		items = append(items, selectItem{fmt.Sprintf("%-*s", width, a.addr), cleanDesc(targets, a)})
	}
	items = append(items, selectItem{"Change nothing", ""})
	i, ok := runSelect("Use which address for "+targetNames(targets)+"?", items)
	if !ok || i == len(good) {
		return
	}
	for _, t := range targets {
		if _, works := good[i].ms[t.id]; works {
			s.applyAddress(t, good[i].addr)
		} else {
			notify("%s left at %s: %s doesn't work with it", t.name, t.addr, good[i].addr)
		}
	}
}

func cleanDesc(targets []cleanTarget, a cleanAddr) string {
	desc := latencyText(a.worst())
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
		if t.addr == a.addr {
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

func (s *menuSession) applyAddress(t cleanTarget, addr string) {
	if t.addr == addr {
		notify("%s already uses %s", t.name, addr)
		return
	}
	ctx, cancel := call()
	defer cancel()
	if _, err := s.c.EntrySetAddress(ctx, &emxv1.EntryAddressRequest{Id: t.id, Address: addr}); err != nil {
		notify("%s: error: %v", t.name, err)
		return
	}
	notify("%s now uses %s (was %s)", t.name, addr, t.addr)
}

// useAnyway sets a typed address that failed its test, if wanted: the entry's
// server may just be down.
func (s *menuSession) useAnyway(targets []cleanTarget, addrs []string) {
	items := []selectItem{{"Change nothing", ""}}
	for _, a := range addrs {
		items = append(items, selectItem{"Use " + a + " anyway", "failed the test"})
	}
	if i, ok := runSelect("It didn't work. Set it all the same?", items); ok && i > 0 {
		for _, t := range targets {
			s.applyAddress(t, addrs[i-1])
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
	s.applyAddress(cleanTarget{id: e.Id, name: e.Name, addr: host}, in)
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

func ago(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "moments"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%d days", int(d.Hours()/24))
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
