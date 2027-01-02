package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/signal"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	emxv1 "github.com/ehsan200/em-xray/api/emxv1"
	"github.com/ehsan200/em-xray/core/xray"
	"github.com/ehsan200/em-xray/internal/cfscan"
	"github.com/spf13/cobra"
)

const (
	defaultScanPort      = 443
	defaultScanPerSubnet = 3
	defaultScanTest      = 199
	scanTestTimeout      = 5   // seconds per address
	maxScanTest          = 199 // the daemon takes 200; one is the current address
	// A custom list up to this long is scanned whole unless told otherwise.
	scanWholeList = 20000
	scanShown     = 15 // rows printed / offered
	scanFinalists = 5  // measured a second time
)

// cfScan is cfscan.Scan, replaced in tests.
var cfScan = cfscan.Scan

type scanOpts struct {
	entryID   uint32 // 0 => only list what answers
	ips       string // file to read addresses from; "" => Cloudflare's ranges
	out       string // file to write everything that answered to
	via       string // vpn:NAME | iface:NAME, "" => the entry's own way out
	url       string
	spoof     string // fake SNI to show; "" => the entry's own setting
	download  bool   // test with a 64 KB download instead of a tiny request
	port      int    // 0 => the entry's
	perSubnet int    // 0 => every address; -1 => default for the list
	rate      int
	test      int
	timeout   int
	apply     bool
}

func scanCmd() *cobra.Command {
	var o scanOpts
	var all bool
	var vpnName, iface string
	c := &cobra.Command{
		Use:   "scan [entry-id]",
		Short: "find Cloudflare IPs that work from this server, and rank them through an entry",
		Long: "Any Cloudflare edge address serves any site behind Cloudflare, but networks\n" +
			"block or throttle many of them. This connects to a sample of them (3 per /24\n" +
			"by default), then sends one tiny request through the entry via each of the\n" +
			"fastest that answered, ranks those that carried it, and offers to switch the\n" +
			"entry to the best. --download tests with 64 KB instead: slower, but it also\n" +
			"weeds out addresses that connect and are then throttled.\n" +
			"The entry keeps its SNI, Host, port and credentials; only the address changes.\n\n" +
			"Without an entry it only lists the addresses that answer.\n\n" +
			"  emx scan 3                          scan on entry 3's port, test, choose\n" +
			"  emx scan 3 --vpn office --apply     through a VPN; the entry uses it from then on\n" +
			"  emx scan 3 --ips cf_clean.json      start from a masscan result\n" +
			"  emx scan -p 2087 --all --rate 7000 -o cf_clean.json\n" +
			"  emx scan -p 2087 --ips ranges.txt --all --rate 7000 -o cf_clean.json\n\n" +
			"The last two are what masscan -p2087 -iL ranges.txt --rate 7000 -oJ cf_clean.json does.\n" +
			"Ctrl-C during the scan stops it and carries on with what answered so far.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			switch {
			case all && cmd.Flags().Changed("per-24"):
				return fmt.Errorf("--all and --per-24 are exclusive")
			case all:
				o.perSubnet = 0
			case !cmd.Flags().Changed("per-24"):
				o.perSubnet = -1
			case o.perSubnet < 1:
				return fmt.Errorf("--per-24 must be at least 1 (or use --all)")
			}
			if o.rate < 1 || o.rate > cfscan.MaxRate {
				return fmt.Errorf("--rate must be 1 to %d", cfscan.MaxRate)
			}
			if o.test < 1 || o.test > maxScanTest {
				return fmt.Errorf("--test must be 1 to %d", maxScanTest)
			}
			if cmd.Flags().Changed("port") && (o.port < 1 || o.port > 65535) {
				return fmt.Errorf("bad port %d", o.port)
			}
			var err error
			if o.via, err = viaFlags(vpnName, iface); err != nil {
				return err
			}
			if len(args) == 0 && !strings.HasPrefix(o.via, xray.KindVPN+":") {
				if o.apply {
					return fmt.Errorf("--apply needs an entry id")
				}
				return runScan(cmd.Context(), nil, cmd.OutOrStdout(), cmd.ErrOrStderr(), o)
			}
			if len(args) == 1 {
				if o.entryID, err = parseID(args[0]); err != nil {
					return err
				}
			} else if o.apply {
				return fmt.Errorf("--apply needs an entry id")
			}
			cl, conn, err := dialReady(cmd.Context())
			if err != nil {
				return errDaemon(err)
			}
			defer conn.Close()
			return runScan(cmd.Context(), cl, cmd.OutOrStdout(), cmd.ErrOrStderr(), o)
		},
	}
	f := c.Flags()
	f.IntVarP(&o.port, "port", "p", 0, fmt.Sprintf("port to scan without an entry (default %d); with one, its own port is used", defaultScanPort))
	f.StringVar(&vpnName, "vpn", "", "scan and test through this VPN (emx vpn ls); on apply the entry uses it too")
	f.StringVar(&iface, "iface", "", "the same through a network interface")
	f.StringVar(&o.spoof, "spoof", "", "test with this fake `SNI` shown first, see emx entry spoof (none = without); on apply the entry keeps it")
	f.BoolVar(&o.download, "download", false, "test with a 64 KB download, to catch throttled addresses")
	f.StringVar(&o.ips, "ips", "", "`file` of IPs, CIDRs or A-B ranges, or masscan -oJ output (default: Cloudflare's published ranges)")
	f.IntVar(&o.perSubnet, "per-24", defaultScanPerSubnet, "random addresses to try per /24")
	f.BoolVar(&all, "all", false, "try every address (1.5 million; about 13 minutes at the default rate)")
	f.IntVar(&o.rate, "rate", cfscan.DefaultRate, "connection attempts per second")
	f.IntVar(&o.test, "test", defaultScanTest, "how many of the fastest to test through the entry")
	f.IntVar(&o.timeout, "timeout", 0, "per-address test timeout in seconds (0 = 5, or 10 with --download)")
	f.StringVar(&o.url, "url", "", "test URL (default: a tiny request)")
	f.BoolVar(&o.apply, "apply", false, "switch the entry to the best address without asking")
	f.StringVarP(&o.out, "output", "o", "", "write every address that answered to this `file` (masscan JSON layout)")
	return c
}

func entryAddressCmd() *cobra.Command {
	var vpnName, iface string
	c := &cobra.Command{
		Use:   "address <id> <ip-or-host>",
		Short: "switch a Cloudflare-fronted entry to another edge address (SNI and Host kept)",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parseID(args[0])
			if err != nil {
				return err
			}
			via, err := viaFlags(vpnName, iface)
			if err != nil {
				return err
			}
			return withClient(cmd, func(ctx context.Context, cl emxv1.DaemonClient) error {
				return setEntryAddress(ctx, cl, cmd.OutOrStdout(), id, args[1], via, "")
			})
		},
	}
	c.Flags().StringVar(&vpnName, "vpn", "", "also reach it through this VPN from now on")
	c.Flags().StringVar(&iface, "iface", "", "also reach it through this network interface from now on")
	return c
}

func entryViaCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "via <id> <vpn:NAME|iface:NAME|none>",
		Short: "reach an entry's server through a VPN or interface (blocked while that is down)",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parseID(args[0])
			if err != nil {
				return err
			}
			return withClient(cmd, func(ctx context.Context, cl emxv1.DaemonClient) error {
				reply, err := cl.EntrySetVia(ctx, &emxv1.EntryViaRequest{Id: id, Via: args[1]})
				if err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "%s now leaves by %s\n", reply.Entry.Name, viaLabel(reply.Entry.Via))
				return nil
			})
		},
	}
}

func entrySpoofCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "spoof <id> <[method:]domain|none>",
		Short: "show the network a fake SNI ahead of an entry's real one",
		Long: "For networks that block sites by TLS server name. Ahead of every connection to\n" +
			"the entry's server, one forged packet names <domain>, a site the network allows.\n" +
			"The server drops it, so the entry itself works as before. Methods differ in why:\n\n" +
			"  auto   an old timestamp and an unexpected TCP signature (default)\n" +
			"  ts     only the old timestamp\n" +
			"  md5    only the signature; some servers read the packet all the same\n" +
			"  ttlN   the packet only travels N hops: more than to the filter, fewer than\n" +
			"         to the server\n" +
			"  seq    an old sequence number; filters that follow connections notice\n\n" +
			"  emx entry spoof 3 www.example.com\n" +
			"  emx entry spoof 3 ttl8:www.example.com\n\n" +
			"What works depends on the network and changes: compare `emx scan <id>` with and\n" +
			"without --spoof. Needs Linux and a daemon running as root.",
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parseID(args[0])
			if err != nil {
				return err
			}
			return withClient(cmd, func(ctx context.Context, cl emxv1.DaemonClient) error {
				reply, err := cl.EntrySetSpoof(ctx, &emxv1.EntrySpoofRequest{Id: id, Sni: args[1]})
				if err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "%s: fake SNI %s\n", reply.Entry.Name, spoofLabel(reply.Entry.Spoof))
				return nil
			})
		},
	}
}

func spoofLabel(sni string) string {
	if sni == "" {
		return "off"
	}
	return sni
}

func viaLabel(via string) string {
	if via == "" || via == "none" {
		return "the default route"
	}
	return via
}

// viaFlags merges --vpn and --iface into one way out.
func viaFlags(vpnName, iface string) (string, error) {
	switch {
	case vpnName != "" && iface != "":
		return "", fmt.Errorf("--vpn and --iface are exclusive")
	case vpnName != "":
		return xray.CanonicalVia(xray.KindVPN + ":" + vpnName)
	case iface != "":
		return xray.CanonicalVia(xray.KindIface + ":" + iface)
	}
	return "", nil
}

// viaIface is the network interface via leads out of right now.
func viaIface(ctx context.Context, cl emxv1.DaemonClient, via string) (string, error) {
	if via == "" || via == "none" {
		return "", nil
	}
	kind, name, err := xray.ParseTarget(via)
	if err != nil || kind == xray.KindIface {
		return name, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	list, err := cl.VpnList(ctx, &emxv1.Empty{})
	if err != nil {
		return "", err
	}
	for _, v := range list.Vpns {
		if v.Name != name {
			continue
		}
		if v.Iface == "" {
			return "", fmt.Errorf("VPN %s is not connected (emx vpn start %s)", name, name)
		}
		return v.Iface, nil
	}
	return "", fmt.Errorf("no VPN named %q (emx vpn ls)", name)
}

func setEntryAddress(ctx context.Context, cl emxv1.DaemonClient, out io.Writer, id uint32, addr, via, fake string) error {
	reply, err := cl.EntrySetAddress(ctx, &emxv1.EntryAddressRequest{Id: id, Address: addr, Via: via, Spoof: fake})
	if err != nil {
		return err
	}
	suffix := ""
	if via != "" && via != "none" {
		suffix = " via " + via
	}
	fmt.Fprintf(out, "%s now dials %s%s\n", reply.Entry.Name, addr, suffix)
	return nil
}

// runScan is the whole flow: scan, optionally save, test through the entry,
// rank, switch. cl may be nil when o names no entry and no VPN.
func runScan(ctx context.Context, cl emxv1.DaemonClient, out, errOut io.Writer, o scanOpts) error {
	var e scanTarget
	if o.entryID != 0 {
		var err error
		if e, err = scanEntry(ctx, cl, &o); err != nil {
			return err
		}
		if e.fixed != nil {
			return e.fixed
		}
	} else if o.port == 0 {
		o.port = defaultScanPort
	}
	addrs, err := scanList(&o, errOut)
	if err != nil {
		return err
	}
	hits, err := scanFrom(ctx, cl, errOut, o, addrs)
	if err != nil {
		return err
	}
	if o.out != "" {
		if err := writeHits(o.out, hits, o.port); err != nil {
			return err
		}
		fmt.Fprintf(errOut, "wrote %d addresses to %s\n", len(hits), o.out)
	}

	if o.entryID == 0 {
		tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "ADDRESS\tCONNECT")
		for _, h := range cfscan.Spread(hits, scanShown) {
			fmt.Fprintf(tw, "%s\t%s\n", h.Addr, latencyText(max(1, int32(h.RTT.Milliseconds()))))
		}
		tw.Flush()
		fmt.Fprintf(out, "\n%d of %d answered. Answering doesn't prove an address carries traffic: emx scan <entry-id> tests that.\n", len(hits), len(addrs))
		return nil
	}

	results, err := testHits(ctx, cl, errOut, o, e, hits)
	if err != nil {
		return err
	}
	good := finalists(ctx, cl, o, rankScan(results))
	printScan(out, good, results, e.addr)
	if len(good) == 0 {
		return fmt.Errorf("no address carried %s", e.name)
	}

	pick := ""
	switch {
	case o.apply:
		pick = good[0].Name
	case interactive():
		items := make([]selectItem, 0, scanShown+1)
		for _, r := range good[:min(scanShown, len(good))] {
			items = append(items, selectItem{r.Name, latencyText(r.LatencyMs)})
		}
		items = append(items, selectItem{"Keep " + e.addr, "change nothing"})
		i, ok := runSelect("Switch "+e.name+" to", items)
		if !ok || i == len(items)-1 {
			return nil
		}
		pick = good[i].Name
	default:
		fmt.Fprintf(out, "switch with:  emx entry address %d %s%s\n", o.entryID, good[0].Name, viaFlag(o.via))
		if o.spoof != "" {
			fmt.Fprintf(out, "and:          emx entry spoof %d %s\n", o.entryID, o.spoof)
		}
		return nil
	}
	setCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return setEntryAddress(setCtx, cl, out, o.entryID, pick, o.via, o.spoof)
}

// writeHits saves hits in masscan's JSON layout.
func writeHits(file string, hits []cfscan.Hit, port int) error {
	f, err := os.Create(file)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(f) // a full scan can have a million
	return errors.Join(cfscan.WriteJSON(w, hits, port), w.Flush(), f.Close())
}

func viaFlag(via string) string {
	kind, name, ok := strings.Cut(via, ":")
	if !ok {
		return ""
	}
	return " --" + kind + " " + name
}

// scanList picks the addresses to try.
func scanList(o *scanOpts, errOut io.Writer) ([]netip.Addr, error) {
	set := cfscan.Cloudflare()
	if o.ips != "" {
		f, err := os.Open(o.ips)
		if err != nil {
			return nil, err
		}
		var skipped int
		set, skipped, err = cfscan.ParseList(f, o.port)
		f.Close()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", o.ips, err)
		}
		if skipped > 0 {
			fmt.Fprintf(errOut, "skipped %d private or reserved addresses\n", skipped)
		}
	}
	per := o.perSubnet
	if per < 0 {
		per = defaultScanPerSubnet
		if o.ips != "" && set.Len() <= scanWholeList {
			per = 0
		}
	}
	return set.Pick(per), nil
}

// scanFrom connects to addrs by o.via and returns those that answered.
func scanFrom(ctx context.Context, cl emxv1.DaemonClient, errOut io.Writer, o scanOpts, addrs []netip.Addr) ([]cfscan.Hit, error) {
	iface, err := viaIface(ctx, cl, o.via)
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(errOut, "scanning %d addresses on port %d via %s, about %s…\n",
		len(addrs), o.port, viaLabel(o.via), (time.Duration(len(addrs)/o.rate+1) * time.Second).String())
	scanCtx, stop := signal.NotifyContext(ctx, os.Interrupt)
	defer stop() // from then on Ctrl-C quits as usual
	hits, err := cfScan(scanCtx, addrs, cfscan.Options{
		Port: o.port, Rate: o.rate, Iface: iface,
		Progress: func(done, open int) {
			if interactive() {
				fmt.Fprintf(errOut, "\r\033[K%d/%d tried, %d answer", done, len(addrs), open)
			}
		},
	})
	if interactive() {
		fmt.Fprintln(errOut)
	}
	if err != nil {
		return nil, err
	}
	if len(hits) == 0 {
		return nil, errors.New("stopped before any address answered")
	}
	if scanCtx.Err() != nil {
		fmt.Fprintln(errOut, "scan stopped early")
	}
	return hits, nil
}

// testHits sends a request through the entry by its current address and the
// fastest of hits.
func testHits(ctx context.Context, cl emxv1.DaemonClient, errOut io.Writer, o scanOpts, e scanTarget, hits []cfscan.Hit) ([]*emxv1.TestResult, error) {
	try := []string{e.addr}
	for _, h := range cfscan.Spread(hits, o.test) {
		if a := h.Addr.String(); a != e.addr {
			try = append(try, a)
		}
	}
	with := ""
	if o.spoof != "" && o.spoof != "none" {
		with = " with the fake SNI " + o.spoof
	}
	fmt.Fprintf(errOut, "testing %s through the %d fastest and its current address%s…\n", e.name, len(try)-1, with)
	if o.timeout == 0 && !o.download {
		o.timeout = scanTestTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()
	reply, err := cl.Test(ctx, &emxv1.TestRequest{
		Kind: "entry", Id: o.entryID, Addresses: try, Via: o.via, Spoof: o.spoof, TimeoutSec: int32(o.timeout), Url: o.url, Download: o.download,
	})
	if err != nil {
		return nil, err
	}
	return reply.Results, nil
}

// finalists measures the leaders of a test again, by themselves: with a whole
// batch at once the times say more about this server than about the addresses.
// One that fails this time goes last.
func finalists(ctx context.Context, cl emxv1.DaemonClient, o scanOpts, good []*emxv1.TestResult) []*emxv1.TestResult {
	n := min(len(good), scanFinalists)
	if n < 2 {
		return good
	}
	req := &emxv1.TestRequest{Kind: "entry", Id: o.entryID, Via: o.via, Spoof: o.spoof, TimeoutSec: scanTestTimeout, Url: o.url, Download: o.download}
	if o.timeout > 0 {
		req.TimeoutSec = int32(o.timeout)
	} else if o.download {
		req.TimeoutSec = 0
	}
	for _, r := range good[:n] {
		req.Addresses = append(req.Addresses, r.Name)
	}
	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()
	reply, err := cl.Test(ctx, req)
	if err != nil {
		return good // the first round stands
	}
	again := rankScan(reply.Results)
	rest := slices.DeleteFunc(slices.Clone(good), func(r *emxv1.TestResult) bool {
		return slices.ContainsFunc(again, func(a *emxv1.TestResult) bool { return a.Name == r.Name })
	})
	// Unstable leaders after those that were only measured once.
	slices.SortStableFunc(rest, func(a, b *emxv1.TestResult) int {
		lost := func(r *emxv1.TestResult) int {
			if slices.Contains(req.Addresses, r.Name) {
				return 1
			}
			return 0
		}
		return lost(a) - lost(b)
	})
	return append(again, rest...)
}

// scanTarget is the entry a scan is for.
type scanTarget struct {
	name, addr string
	fixed      error // why its address can't be another one, nil if it can
}

// scanEntry looks the entry up before minutes are spent scanning, and takes
// the port and way out from it.
func scanEntry(ctx context.Context, cl emxv1.DaemonClient, o *scanOpts) (scanTarget, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	list, err := cl.EntryList(ctx, &emxv1.Empty{})
	if err != nil {
		return scanTarget{}, err
	}
	i := slices.IndexFunc(list.Entries, func(e *emxv1.EntryInfo) bool { return e.Id == o.entryID })
	if i < 0 {
		return scanTarget{}, fmt.Errorf("no entry with id %d", o.entryID)
	}
	e := list.Entries[i]
	if e.IsMaster {
		return scanTarget{}, fmt.Errorf("%s has a dialer: pool nodes dial its server, so a scan from this box says nothing about it", e.Name)
	}
	cfg, err := cl.EntryGetConfig(ctx, &emxv1.IdRequest{Id: e.Id})
	if err != nil {
		return scanTarget{}, err
	}
	host, port, ok := xray.OutboundEndpoint(cfg.Json)
	if !ok {
		return scanTarget{}, fmt.Errorf("%s has no server address", e.Name)
	}
	if o.port != 0 && o.port != port {
		return scanTarget{}, fmt.Errorf("%s uses port %d, so that is the port to scan; drop --port", e.Name, port)
	}
	o.port = port
	if o.via == "" {
		o.via = e.Via
	}
	if name := xray.OutboundIface(cfg.Json); o.via == "" && name != "" {
		o.via = xray.KindIface + ":" + name
	}
	t := scanTarget{name: e.Name, addr: host}
	if _, err := xray.WithEdgeAddress(cfg.Json, host); err != nil {
		t.fixed = fmt.Errorf("%s: %w", e.Name, err)
	}
	return t, nil
}

// rankScan returns the addresses that carried the entry, fastest first.
func rankScan(results []*emxv1.TestResult) []*emxv1.TestResult {
	var good []*emxv1.TestResult
	for _, r := range results {
		if r.Error == "" {
			good = append(good, r)
		}
	}
	slices.SortStableFunc(good, func(a, b *emxv1.TestResult) int { return int(a.LatencyMs - b.LatencyMs) })
	return good
}

func printScan(out io.Writer, good, all []*emxv1.TestResult, current string) {
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ADDRESS\tTIME\t")
	for i, r := range good {
		mark := ""
		if r.Name == current {
			mark = "current"
		}
		if i < scanShown || mark != "" {
			fmt.Fprintf(tw, "%s\t%s\t%s\n", r.Name, latencyText(r.LatencyMs), mark)
		}
	}
	errs := map[string]int{}
	for _, r := range all {
		if r.Error == "" {
			continue
		}
		errs[r.Error]++
		if r.Name == current {
			fmt.Fprintf(tw, "%s\t-\tcurrent, FAIL: %s\n", r.Name, r.Error)
		}
	}
	tw.Flush()
	fmt.Fprintf(out, "\n%d of %d carried traffic\n", len(good), len(all))
	if len(good) == 0 {
		for msg, n := range errs {
			fmt.Fprintf(out, "  %d× %s\n", n, msg)
		}
	}
}
