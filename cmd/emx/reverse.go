package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
	emxv1 "github.com/ehsan200/em-xray/api/emxv1"
	"github.com/ehsan200/em-xray/core/xray"
	"github.com/spf13/cobra"
)

func reverseCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "reverse",
		Aliases: []string{"tunnel"},
		Short:   "reverse tunnels: users connect to one server, another one gives the internet",
		Long: "Opens the step-by-step setup.\n\n" +
			"  users → INTERNAL server ⇐ tunnel ⇐ EXTERNAL server → internet\n\n" +
			"The external server gives the final internet. It dials the internal one, so\n" +
			"the internal server needs no way out of its own. Start on either server: the\n" +
			"setup ends with one line to paste on the other.\n\n" +
			"Without the menu:\n\n" +
			"  internal:  emx in add mytunnel -t vless-reality-xhttp --to tunnel --host 203.0.113.10 --port 443\n" +
			"  external:  emx entry add mytunnel --reverse direct --link '<the link it printed>'\n" +
			"  internal:  emx in add users --to reverse:mytunnel",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return runMenu(cmd, "reverse") },
	}
}

const (
	sideInternal = "INTERNAL"
	sideExternal = "EXTERNAL"
)

// reverseDiagram draws the chain with this server's place in it marked.
func reverseDiagram(here string) string {
	mark := func(side string) string {
		if side == here {
			return styleSelected.Render("[" + side + " server: you are here]")
		}
		return "[" + side + " server]"
	}
	return "  users → " + mark(sideInternal) + " ⇐ tunnel ⇐ " + mark(sideExternal) + " → final internet\n"
}

func reverseIntro() {
	fmt.Println("\n" + reverseDiagram("") +
		"\n  EXTERNAL  gives the final internet. It dials the internal server and keeps that open." +
		"\n  INTERNAL  is where your users connect. It needs no internet of its own.\n")
}

// reverseMenu lists both kinds of tunnel ends on this server.
func (s *menuSession) reverseMenu() {
	for {
		tunnels, entries, err := s.reverseEnds()
		if err != nil {
			notify("error: %v", err)
			return
		}
		var items []selectItem
		for _, in := range tunnels {
			desc := "this server is INTERNAL · the external server connects to " + inboundEndpoint(in)
			if !in.Enabled {
				desc += " · disabled"
			}
			items = append(items, selectItem{in.Name, desc})
		}
		for _, e := range entries {
			items = append(items, selectItem{e.Name, "this server is EXTERNAL · final internet leaves by " + e.Reverse})
		}
		n := len(items)
		if n == 0 {
			reverseIntro()
		}
		items = append(items, selectItem{"+ Set up a tunnel", "step by step; start on either server"}, selectItem{"← Back", ""})
		i, ok := runSelect("Reverse tunnels", items)
		switch {
		case !ok || i == n+1:
			return
		case i == n:
			s.reverseSetup()
		case i < len(tunnels):
			s.tunnelActions(tunnels[i])
		default:
			s.reverseEntryActions(entries[i-len(tunnels)])
		}
	}
}

func (s *menuSession) reverseEnds() ([]*emxv1.InboundInfo, []*emxv1.EntryInfo, error) {
	ctx, cancel := call()
	defer cancel()
	ins, err := s.c.InboundList(ctx, &emxv1.Empty{})
	if err != nil {
		return nil, nil, err
	}
	ents, err := s.c.EntryList(ctx, &emxv1.Empty{})
	if err != nil {
		return nil, nil, err
	}
	var tunnels []*emxv1.InboundInfo
	for _, in := range ins.Inbounds {
		if in.Target == xray.TargetTunnel {
			tunnels = append(tunnels, in)
		}
	}
	var entries []*emxv1.EntryInfo
	for _, e := range ents.Entries {
		if e.Reverse != "" {
			entries = append(entries, e)
		}
	}
	return tunnels, entries, nil
}

func (s *menuSession) reverseSetup() {
	reverseIntro()
	i, ok := runSelect("Which one is THIS server?", []selectItem{
		{"INTERNAL", "users connect here; it gets its internet from the other server"},
		{"EXTERNAL", "it gives the final internet and dials the internal server"},
		{"← Back", ""},
	})
	if !ok || i == 2 {
		return
	}
	side, other := sideInternal, sideExternal
	if i == 1 {
		side, other = sideExternal, sideInternal
	}
	fmt.Println("\n" + reverseDiagram(side))
	i, ok = runSelect("Did you already start on the "+other+" server?", []selectItem{
		{"No, start here", "you get one line to paste on the " + other + " server"},
		{"Yes, paste what it gave me", ""},
		{"← Back", ""},
	})
	if !ok || i == 2 {
		return
	}
	switch {
	case side == sideInternal && i == 0:
		s.internalStart()
	case side == sideInternal:
		s.internalFinish()
	case i == 0:
		s.externalStart()
	default:
		s.externalFinish()
	}
}

// tunnelFront is how the external server reaches the internal one.
type tunnelFront struct {
	template string
	host     string
	port     int
	path     string       // "" = emx chooses
	own      *emxv1.Front // the user's own proxy, when the tunnel goes through one
}

// askFront asks how the internal server is reached.
func askFront(step string, onInternal bool) (tunnelFront, bool) {
	var f tunnelFront
	items := []selectItem{
		{"REALITY", "looks like a real site; the INTERNAL server must be able to open one (a domestic site is fine)"},
		{"TLS, self-signed", "works even when the INTERNAL server can open no site at all"},
		{"Caddy + domain", "HTTPS on 443 behind a Caddy that emx sets up on the INTERNAL server"},
		{"My own Caddy", "a Caddy or nginx you already run, with a real certificate; emx doesn't touch it"},
	}
	templates := []string{xray.TunnelReality, xray.TunnelTLS, xray.TunnelCaddy, xray.TunnelProxy}
	i, ok := runSelect(step+" · How should the EXTERNAL server reach the INTERNAL one? (all use XHTTP)", append(items, selectItem{"← Back", ""}))
	if !ok || i == len(templates) {
		return f, false
	}
	f.template = templates[i]
	if f.template == xray.TunnelProxy {
		return askOwnFront()
	}
	whose := "The INTERNAL server's"
	if onInternal {
		whose = "This server's"
	}
	label := whose + " public IP or domain"
	if f.template == xray.TunnelCaddy {
		label = whose + " domain (for example x.example.com)"
	}
	for {
		if f.host, ok = runInput(label, ""); !ok {
			return f, false
		}
		if f.host == "" {
			notify("needed: it is the address the EXTERNAL server dials")
			continue
		}
		if f.template == xray.TunnelCaddy {
			if err := validateCaddyDomain(f.host); err != nil {
				notify("%v", err)
				continue
			}
			return f, true // Caddy listens on 443
		}
		break
	}
	for {
		p, ok := runInput("Port for the tunnel on the INTERNAL server", "443")
		if !ok {
			return f, false
		}
		n, err := strconv.Atoi(p)
		if err == nil && n > 0 && n < 65536 {
			f.port = n
			return f, true
		}
		notify("bad port %q", p)
	}
}

// askOwnFront asks how the EXTERNAL server reaches the user's proxy and how that
// proxy reaches the INTERNAL server.
func askOwnFront() (tunnelFront, bool) {
	f := tunnelFront{template: xray.TunnelProxy}
	var ok bool
	if f.own, ok = askOwnProxy(nil); !ok {
		return f, false
	}
	i, ok := runSelect("Where does the last Caddy before emx run?", []selectItem{
		{"On the INTERNAL server", "emx listens on 127.0.0.1 only, plain HTTP"},
		{"On another machine or in a container", "emx listens on a public port with TLS"},
		{"← Back", ""},
	})
	if !ok || i == 2 {
		return f, false
	}
	label := "Port on 127.0.0.1 that Caddy passes requests to (blank = automatic)"
	if i == 1 {
		f.template, label = xray.TunnelTLS, "Port on the INTERNAL server that Caddy passes requests to"
	}
	for {
		p, ok := runInput(label, "")
		if !ok {
			return f, false
		}
		if p == "" && f.template == xray.TunnelProxy {
			break
		}
		if n, err := strconv.Atoi(p); err == nil && n > 0 && n < 65536 {
			f.port = n
			break
		}
		notify("bad port %q", p)
	}
	f.path, ok = runInput("Path that Caddy passes on, for example /api (blank = random)", "")
	return f, ok
}

// pasteBox prints the one line to carry to the other server.
func pasteBox(other, text string, secret bool) {
	fmt.Println("\n" + lipgloss.NewStyle().Bold(true).Render("NOW GO TO THE "+other+" SERVER") +
		"\n  1. run: emx reverse" +
		"\n  2. Set up a tunnel → " + other + " → Yes, paste what it gave me" +
		"\n  3. paste this whole line:\n\n" + text + "\n")
	if secret {
		fmt.Println("  It contains the tunnel's private key. Send it the way you would send a password.")
	} else {
		fmt.Println("  Whoever has it can connect as your external server. Keep it private.")
	}
	fmt.Println()
}

func (s *menuSession) internalStart() {
	name, ok := runInput("Step 1/3 · Name for this tunnel", "tunnel")
	if !ok {
		return
	}
	f, ok := askFront("Step 2/3", true)
	if !ok {
		return
	}
	ctx, cancel := call()
	reply, err := s.c.InboundAdd(ctx, &emxv1.InboundAddRequest{
		Name: name, Template: f.template, Target: xray.TargetTunnel, PublicHost: f.host, Port: int32(f.port),
		Path: f.path, Front: f.own,
	})
	cancel()
	if err != nil {
		notify("error: %v", err)
		return
	}
	in := reply.Inbound
	if in, ok = s.checkRealitySite(in, true); !ok {
		return
	}
	notify("✓ tunnel %s is ready on this server (INTERNAL)", in.Name)
	s.applyCaddyFor(in)
	showCaddyBlock(in)
	s.offerUsers(in, "Step 3/3")
	pasteBox(sideExternal, in.ShareLink, false)
	fmt.Printf("  Then come back here to check it: Reverse tunnels → %s → Test\n\n", in.Name)
}

func (s *menuSession) internalFinish() {
	code, ok := runInput("Step 1/2 · Paste the setup code from the EXTERNAL server", "")
	if !ok || code == "" {
		return
	}
	if strings.HasPrefix(code, "vless://") {
		notify("that is a link, not a setup code: links go the other way, from INTERNAL to EXTERNAL. Is this server the EXTERNAL one?")
		return
	}
	ctx, cancel := call()
	reply, err := s.c.InboundAdd(ctx, &emxv1.InboundAddRequest{TunnelCode: code})
	cancel()
	if err != nil {
		notify("error: %v", err)
		return
	}
	in := reply.Inbound
	if in, ok = s.checkRealitySite(in, false); !ok {
		return
	}
	notify("✓ tunnel %s is ready on this server (INTERNAL); the EXTERNAL server connects by itself", in.Name)
	s.applyCaddyFor(in)
	showCaddyBlock(in)
	s.offerUsers(in, "Step 2/2")
	s.tunnelTest(in, 20*time.Second)
}

// checkRealitySite makes sure this server can open the site a REALITY tunnel
// borrows its handshake from: xray fetches it for every connection, so a site
// that is blocked here means a tunnel that never connects. rename also changes
// the name the external server asks for; once it has its link, only the site
// behind it can change. ok is false when the user gave up, and the tunnel is
// then removed.
func (s *menuSession) checkRealitySite(in *emxv1.InboundInfo, rename bool) (*emxv1.InboundInfo, bool) {
	if in.Security != "reality" {
		return in, true
	}
	ctx, cancel := call()
	cur, err := s.c.InboundGetConfig(ctx, &emxv1.IdRequest{Id: in.Id})
	cancel()
	var cfg xray.Inbound
	if err == nil {
		err = json.Unmarshal([]byte(cur.Json), &cfg)
	}
	if err != nil {
		notify("error: %v", err)
		return in, true
	}
	changed := false
	for {
		notify("checking that this server can open %s…", cfg.RealityDest)
		err := opensTLS13(cfg.RealityDest)
		if err == nil {
			break
		}
		notify("✗ %v", err)
		site, ok := runInput("REALITY needs an HTTPS site this server can open. Domain of one (a domestic site is fine, esc = cancel)", "")
		if !ok {
			ctx, cancel := call()
			_, err := s.c.InboundRemove(ctx, &emxv1.IdRequest{Id: in.Id})
			cancel()
			if err != nil {
				notify("error: %v", err)
			} else {
				notify("cancelled, nothing was kept. TLS, self-signed needs no site")
			}
			return in, false
		}
		site = strings.TrimSuffix(strings.TrimPrefix(site, "https://"), "/")
		if err := validateCaddyDomain(site); err != nil {
			notify("%v", err)
			continue
		}
		cfg.RealityDest, changed = net.JoinHostPort(site, "443"), true
		if rename {
			cfg.RealitySNI = site
		}
	}
	if !changed {
		return in, true
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		notify("error: %v", err)
		return in, true
	}
	ctx, cancel = call()
	defer cancel()
	reply, err := s.c.InboundSetConfig(ctx, &emxv1.SetConfigRequest{Id: in.Id, Json: string(b)})
	if err != nil {
		notify("error: %v", err)
		return in, true
	}
	return reply.Inbound, true
}

// opensTLS13 reports why this server can't use addr as a REALITY site.
func opensTLS13(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	d := &net.Dialer{Timeout: 6 * time.Second}
	c, err := tls.DialWithDialer(d, "tcp", addr, &tls.Config{ServerName: host, MinVersion: tls.VersionTLS13, NextProtos: []string{"h2", "http/1.1"}})
	if err != nil {
		return fmt.Errorf("this server can't use %s: %w", host, err)
	}
	return c.Close()
}

func (s *menuSession) externalStart() {
	name, ok := runInput("Step 1/3 · Name for this tunnel", "tunnel")
	if !ok {
		return
	}
	f, ok := askFront("Step 2/3", false)
	if !ok {
		return
	}
	code, link, err := xray.NewTunnelFromExternal(xray.TunnelSpec{
		Name: name, Template: f.template, Host: f.host, Port: f.port, Path: f.path,
		FrontHost: f.own.GetHost(), FrontAddr: f.own.GetAddr(), FrontPort: int(f.own.GetPort()),
	})
	if err != nil {
		notify("error: %v", err)
		return
	}
	if !s.addReverseEntry(name, link, "Step 3/3") {
		return
	}
	pasteBox(sideInternal, code, true)
	fmt.Print("  This server connects by itself once the INTERNAL one is set up.\n\n")
}

func (s *menuSession) externalFinish() {
	link, ok := runInput("Step 1/3 · Paste the link from the INTERNAL server", "")
	if !ok || link == "" {
		return
	}
	pl, err := xray.ParseLink(link)
	if err == nil {
		err = xray.CheckReverseOutbound(string(pl.Outbound))
	}
	if err != nil {
		notify("error: %v", err)
		return
	}
	name, ok := runInput("Step 2/3 · Name for this tunnel", pl.Name)
	if !ok {
		return
	}
	if !s.addReverseEntry(name, link, "Step 3/3") {
		return
	}
	fmt.Print("\n  Done on both servers. Check it on the INTERNAL server: emx reverse → your tunnel → Test\n\n")
}

// addReverseEntry asks where the final internet leaves and stores the external
// end.
func (s *menuSession) addReverseEntry(name, link, step string) bool {
	target, ok := s.pickExit(step)
	if !ok {
		return false
	}
	ctx, cancel := call()
	reply, err := s.c.EntryAdd(ctx, &emxv1.EntryAddRequest{Name: name, Link: link, Reverse: target})
	cancel()
	if err != nil {
		notify("error: %v", err)
		return false
	}
	notify("✓ tunnel %s is set on this server (EXTERNAL): final internet leaves by %s", reply.Entry.Name, reply.Entry.Reverse)
	return true
}

// pickExit asks where the external server lets tunnel traffic out.
func (s *menuSession) pickExit(step string) (string, bool) {
	title := "Where should the final internet leave from?"
	if step != "" {
		title = step + " · " + title
	}
	i, ok := runSelect(title, []selectItem{
		{"This server's own internet", "sites see this server's IP"},
		{"Something else…", "another entry, WARP, a VPN or a network interface"},
		{"← Back", ""},
	})
	if !ok || i == 2 {
		return "", false
	}
	if i == 0 {
		return xray.TargetDirect, true
	}
	t := s.pickTargetFor(false)
	return t, t != ""
}

// offerUsers creates the inbounds users connect to on the internal server: any
// protocol, any port, as many as they want.
func (s *menuSession) offerUsers(in *emxv1.InboundInfo, step string) {
	for s.offerUser(in, step) {
		step = "Another way in?"
	}
}

// offerUser adds one of them; false when the user is done.
func (s *menuSession) offerUser(in *emxv1.InboundInfo, step string) bool {
	title := "How will users connect to this server?"
	if step != "" {
		title = step + " · " + title
	}
	target := xray.KindReverse + ":" + in.Name
	// Users reach the same server. A Caddy domain is left out: it may lead to
	// Cloudflare, which doesn't pass other ports on.
	host := in.PublicHost
	if isCaddyInboundInfo(in) {
		host = ""
	}
	i, ok := runSelect(title, []selectItem{
		{"VLESS / VMess / Trojan / …", "pick a template; you get a link for phones and computers"},
		{"SOCKS5 + HTTP proxy, public", "one port for both, with a generated user and password"},
		{"SOCKS5 + HTTP proxy, this server only", "127.0.0.1, for programs on this server"},
		{"Done", "add more any time; or point any inbound's target at " + target},
	})
	if !ok || i == 3 {
		return false
	}
	if i == 0 {
		s.inboundAddTo(target, host)
		return true
	}
	template := "socks-public"
	if i == 2 {
		template = "socks"
	}
	name, ok := runInput("Name for the users' inbound", in.Name+"-proxy")
	if !ok {
		return true
	}
	port, ok := askPort()
	if !ok {
		return true
	}
	ctx, cancel := call()
	reply, err := s.c.InboundAdd(ctx, &emxv1.InboundAddRequest{Name: name, Template: template, Target: target, PublicHost: host, Port: port})
	cancel()
	if err != nil {
		notify("error: %v", err)
		return true
	}
	notify("added %s: SOCKS5 and HTTP on :%d → %s", reply.Inbound.Name, reply.Inbound.Port, reply.Inbound.Target)
	if template == "socks-public" && reply.Inbound.ShareLink != "" {
		fmt.Println("\nclient link:\n  " + s.fillHost(reply.Inbound).ShareLink + "\n")
	}
	return true
}

// askPort asks which port an inbound listens on, 0 = automatic.
func askPort() (int32, bool) {
	for {
		p, ok := runInput("Port users connect to (blank = automatic)", "")
		if !ok || p == "" {
			return 0, ok
		}
		if n, err := strconv.Atoi(p); err == nil && n > 0 && n < 65536 {
			return int32(n), true
		}
		notify("bad port %q", p)
	}
}

func (s *menuSession) applyCaddyFor(in *emxv1.InboundInfo) {
	if !isCaddyInboundInfo(in) {
		return
	}
	if err := maybeApplyCaddy(s.cmd); err != nil {
		notify("Caddy apply failed: %v", err)
	}
}

// tunnelActions manages the internal end.
func (s *menuSession) tunnelActions(in *emxv1.InboundInfo) {
	for {
		toggle := selectItem{"Disable", "disconnect the external server; everything is kept"}
		if !in.Enabled {
			toggle = selectItem{"Enable", "let the external server connect again"}
		}
		fmt.Println("\n" + reverseDiagram(sideInternal))
		i, ok := runSelect("Tunnel "+in.Name+" · "+inboundEndpoint(in)+" · users: "+s.tunnelUsers(in), []selectItem{
			{"Test", "is the external server connected, and which IP do sites see"},
			{"Show link for the EXTERNAL server", "to set it up, or set it up again"},
			{"+ Add a way in for users", "any protocol, any port; leaves through this tunnel"},
			{"My own Caddy in front", frontLabel(in)},
			toggle,
			{"Remove", ""},
			{"← Back", ""},
		})
		if !ok || i == 6 {
			return
		}
		switch i {
		case 0:
			s.tunnelTest(in, 0)
		case 1:
			showCaddyBlock(in)
			pasteBox(sideExternal, in.ShareLink, false)
		case 2:
			s.offerUsers(in, "")
		case 3:
			in = s.changeFront(in)
		case 4:
			ctx, cancel := call()
			reply, err := s.c.InboundSetEnabled(ctx, &emxv1.SetEnabledRequest{Id: in.Id, Enabled: !in.Enabled})
			cancel()
			if err != nil {
				notify("error: %v", err)
				continue
			}
			in = reply.Inbound
			notify("%s %s", map[bool]string{true: "enabled", false: "disabled"}[in.Enabled], in.Name)
			s.applyCaddyFor(in)
		case 5:
			if !confirm("Remove tunnel " + in.Name + "? The external server can't connect any more") {
				continue
			}
			ctx, cancel := call()
			_, err := s.c.InboundRemove(ctx, &emxv1.IdRequest{Id: in.Id})
			cancel()
			if err != nil {
				notify("error: %v", err)
				continue
			}
			notify("removed %s", in.Name)
			s.applyCaddyFor(in)
			return
		}
	}
}

func frontLabel(in *emxv1.InboundInfo) string {
	if in.Front == nil {
		return "none · set it if EXTERNAL reaches this server through a Caddy of yours"
	}
	return "now " + dialedAddress(in) + " · certificate for " + in.Front.Host
}

// changeFront sets the user's own proxy on an existing tunnel. The link changes
// with it, so the external server needs the new one.
func (s *menuSession) changeFront(in *emxv1.InboundInfo) *emxv1.InboundInfo {
	f, ok := askOwnProxy(in.Front)
	if !ok {
		return in
	}
	path, ok := runInput("Path that Caddy passes on", in.Path)
	if !ok {
		return in
	}
	ctx, cancel := call()
	reply, err := s.c.InboundSetFront(ctx, &emxv1.InboundFrontRequest{Id: in.Id, Front: f, Path: path})
	cancel()
	if err != nil {
		notify("error: %v", err)
		return in
	}
	notify("✓ saved. Remove the tunnel on the EXTERNAL server and set it up again with this link")
	showCaddyBlock(reply.Inbound)
	pasteBox(sideExternal, reply.Inbound.ShareLink, false)
	return reply.Inbound
}

// tunnelUsers names the inbounds leaving through a tunnel.
func (s *menuSession) tunnelUsers(in *emxv1.InboundInfo) string {
	ctx, cancel := call()
	defer cancel()
	reply, err := s.c.InboundList(ctx, &emxv1.Empty{})
	if err != nil {
		return "unknown"
	}
	var names []string
	for _, o := range reply.Inbounds {
		if o.Target == xray.KindReverse+":"+in.Name {
			names = append(names, o.Name)
		}
	}
	if len(names) == 0 {
		return "no way in yet"
	}
	return strings.Join(names, ", ")
}

// tunnelTest fetches a page through the tunnel, retrying for up to wait while
// the external server is still connecting.
func (s *menuSession) tunnelTest(in *emxv1.InboundInfo, wait time.Duration) {
	var reply *emxv1.TunnelTestReply
	var err error
	runProgress("Testing tunnel "+in.Name, func(ctx context.Context, say func(string)) {
		say("asking for a page through the EXTERNAL server")
		for deadline := time.Now().Add(wait); ; {
			tctx, cancel := context.WithTimeout(ctx, 40*time.Second)
			reply, err = s.c.TunnelTest(tctx, &emxv1.TunnelTestRequest{Id: in.Id})
			cancel()
			if err != nil || reply.Error == "" || ctx.Err() != nil || time.Now().After(deadline) {
				return
			}
			say("not connected yet, trying again")
			select {
			case <-ctx.Done():
			case <-time.After(2 * time.Second):
			}
		}
	})
	switch {
	case err != nil:
		notify("error: %v", err)
	case reply == nil:
	case reply.Error != "":
		notify("✗ tunnel %s carries no traffic: %s", in.Name, reply.Error)
		fmt.Printf("  Check that the EXTERNAL server is set up and running, that it can reach %s,\n"+
			"  and that the port is open in this server's firewall.\n\n", dialedAddress(in))
		showCaddyBlock(in)
	default:
		msg := fmt.Sprintf("✓ tunnel %s works · %d ms", in.Name, reply.LatencyMs)
		if reply.ExitIp != "" {
			msg += " · final internet IP: " + reply.ExitIp
		}
		notify("%s", msg)
	}
}

// reverseEntryActions manages the external end.
func (s *menuSession) reverseEntryActions(e *emxv1.EntryInfo) {
	for {
		fmt.Println("\n" + reverseDiagram(sideExternal))
		i, ok := runSelect("Tunnel "+e.Name+" · final internet leaves by "+e.Reverse, []selectItem{
			{"Change where the final internet leaves", "now " + e.Reverse},
			{"How to test", ""},
			{"Edit JSON", "the connection to the internal server"},
			{"Remove", ""},
			{"← Back", ""},
		})
		if !ok || i == 4 {
			return
		}
		switch i {
		case 0:
			target, ok := s.pickExit("")
			if !ok {
				continue
			}
			ctx, cancel := call()
			reply, err := s.c.EntrySetReverse(ctx, &emxv1.EntryReverseRequest{Id: e.Id, Target: target})
			cancel()
			if err != nil {
				notify("error: %v", err)
				continue
			}
			e = reply.Entry
			notify("%s: final internet now leaves by %s", e.Name, e.Reverse)
		case 1:
			fmt.Print("\n  Only the INTERNAL server can send traffic into the tunnel, so test it there:\n  emx reverse → your tunnel → Test\n\n")
		case 2:
			s.editConfig("entry", e.Id, false)
		case 3:
			if !confirm("Remove tunnel " + e.Name + "? Users of the INTERNAL server lose their internet") {
				continue
			}
			ctx, cancel := call()
			_, err := s.c.EntryRemove(ctx, &emxv1.IdRequest{Id: e.Id})
			cancel()
			if err != nil {
				notify("error: %v", err)
				continue
			}
			notify("removed %s", e.Name)
			return
		}
	}
}

func inboundEndpoint(in *emxv1.InboundInfo) string {
	if in.Port == 0 && in.Listen != "" {
		return in.PublicHost + " (Caddy)"
	}
	return fmt.Sprintf(":%d", in.Port)
}

// dialedAddress is what the external server connects to.
func dialedAddress(in *emxv1.InboundInfo) string {
	if pl, err := xray.ParseLink(in.ShareLink); err == nil {
		var ob struct {
			Settings struct {
				Vnext []struct {
					Address string `json:"address"`
					Port    int    `json:"port"`
				} `json:"vnext"`
			} `json:"settings"`
		}
		if json.Unmarshal(pl.Outbound, &ob) == nil && len(ob.Settings.Vnext) > 0 {
			return net.JoinHostPort(ob.Settings.Vnext[0].Address, strconv.Itoa(ob.Settings.Vnext[0].Port))
		}
	}
	return in.PublicHost
}
