package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	emxv1 "github.com/ehsan200/em-xray/api/emxv1"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// vpnTimeout covers the slowest restart: stop, restart daemons, IPsec, L2TP.
const vpnTimeout = 4 * time.Minute

func vpnCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "vpn",
		Short: "start, stop and watch VPN tunnels (L2TP/IPsec, OpenVPN, Cisco AnyConnect)",
		Long: "Drives tunnels already configured on this server: L2TP over IPsec\n" +
			"(strongSwan + xl2tpd), OpenVPN systemd units, and Cisco AnyConnect from an\n" +
			"openconnect config file. A started VPN is kept connected, across drops and\n" +
			"emx restarts, until you stop it.\n\n" +
			"A VPN only adds a network interface. emx keeps it from changing this\n" +
			"server's routes, so SSH and everything else stay on the normal connection.\n\n" +
			"  emx vpn find                      what is configured here\n" +
			"  emx vpn add office                put it under emx's control\n" +
			"  emx vpn add lab --openconnect /root/vpn.config\n" +
			"  emx vpn start office\n" +
			"  emx in target 2 vpn:office        send inbound 2 out through it\n\n" +
			"An inbound that leaves by a VPN is blocked while the VPN is down; it never\n" +
			"falls back to this server's own address.",
		RunE: func(cmd *cobra.Command, _ []string) error { return runMenu(cmd, "vpn") },
	}
	c.AddCommand(vpnFindCmd(), vpnAddCmd(), vpnListCmd(), vpnRemoveCmd(), vpnPasswordCmd(),
		vpnControlCmd("start", "connect and keep connected", "up"),
		vpnControlCmd("stop", "disconnect and stay disconnected", "down"),
		vpnControlCmd("restart", "disconnect and connect again", "reconnect"))
	return c
}

func vpnFindCmd() *cobra.Command {
	return &cobra.Command{
		Use: "find", Short: "list VPNs configured on this server that emx can control", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return withClientTimeout(cmd, 30*time.Second, func(ctx context.Context, cl emxv1.DaemonClient) error {
				reply, err := cl.VpnCandidates(ctx, &emxv1.Empty{})
				if err != nil {
					return err
				}
				if len(reply.Candidates) == 0 {
					fmt.Fprintln(cmd.OutOrStdout(), "nothing found that isn't added already")
					return nil
				}
				tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
				fmt.Fprintln(tw, "NAME\tTYPE\tUSES")
				for _, c := range reply.Candidates {
					fmt.Fprintf(tw, "%s\t%s\t%s\n", c.Name, c.Note, c.Detail)
				}
				return tw.Flush()
			})
		},
	}
}

func vpnAddCmd() *cobra.Command {
	var from, config, passFile string
	c := &cobra.Command{
		Use: "add [name]", Short: "control a VPN listed by `emx vpn find`, or an openconnect config (doesn't connect it)", Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			req := &emxv1.VpnAddRequest{From: from}
			if len(args) == 1 {
				req.Name = args[0]
			}
			if config != "" {
				if from != "" {
					return fmt.Errorf("--from and --openconnect are exclusive")
				}
				if req.Name == "" {
					return fmt.Errorf("give it a name: emx vpn add <name> --openconnect %s", config)
				}
				var err error
				if req.Openconnect, err = filepath.Abs(config); err != nil {
					return err
				}
				if req.Password, err = readVPNPassword(cmd, passFile); err != nil {
					return err
				}
			} else if passFile != "" {
				return fmt.Errorf("--password-file goes with --openconnect")
			}
			return withClientTimeout(cmd, 30*time.Second, func(ctx context.Context, cl emxv1.DaemonClient) error {
				v, err := cl.VpnAdd(ctx, req)
				if err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "added %s\n%s\n", v.Name, vpnLine(v))
				return nil
			})
		},
	}
	c.Flags().StringVar(&from, "from", "", "the `name` shown by find, to add it under another name")
	c.Flags().StringVar(&config, "openconnect", "", "run this openconnect config `file` (Cisco AnyConnect)")
	c.Flags().StringVar(&passFile, "password-file", "", "read the password from this `file` instead of asking (- = stdin)")
	return c
}

func vpnPasswordCmd() *cobra.Command {
	var passFile string
	c := &cobra.Command{
		Use: "password <name>", Short: "change an openconnect VPN's stored password", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			pass, err := readVPNPassword(cmd, passFile)
			if err != nil {
				return err
			}
			return withClient(cmd, func(ctx context.Context, cl emxv1.DaemonClient) error {
				if _, err := cl.VpnSetPassword(ctx, &emxv1.VpnPasswordRequest{Name: args[0], Password: pass}); err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "saved; used from the next connection (emx vpn restart %s)\n", args[0])
				return nil
			})
		},
	}
	c.Flags().StringVar(&passFile, "password-file", "", "read it from this `file` instead of asking (- = stdin)")
	return c
}

// readVPNPassword takes the password from a file, stdin ("-") or a prompt that
// doesn't echo. Without a terminal to ask on there is none.
func readVPNPassword(cmd *cobra.Command, file string) (string, error) {
	var b []byte
	var err error
	switch {
	case file == "-":
		b, err = io.ReadAll(io.LimitReader(cmd.InOrStdin(), 4096))
	case file != "":
		b, err = os.ReadFile(file)
	case interactive():
		return promptVPNPassword()
	}
	return strings.TrimRight(string(b), "\r\n"), err
}

func promptVPNPassword() (string, error) {
	fmt.Print("VPN password (empty if the config file needs none): ")
	b, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Println()
	return string(b), err
}

func vpnListCmd() *cobra.Command {
	return &cobra.Command{
		Use: "ls", Short: "show VPNs and whether they are connected", Aliases: []string{"list", "status"}, Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return withClientTimeout(cmd, 30*time.Second, func(ctx context.Context, cl emxv1.DaemonClient) error {
				reply, err := cl.VpnList(ctx, &emxv1.Empty{})
				if err != nil {
					return err
				}
				printVPNs(cmd.OutOrStdout(), reply.Vpns)
				return nil
			})
		},
	}
}

func vpnRemoveCmd() *cobra.Command {
	return &cobra.Command{
		Use: "rm <name>", Short: "forget a VPN and undo emx's changes to its configuration",
		Aliases: []string{"remove"}, Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withClient(cmd, func(ctx context.Context, cl emxv1.DaemonClient) error {
				if _, err := cl.VpnRemove(ctx, &emxv1.VpnNameRequest{Name: args[0]}); err != nil {
					return err
				}
				fmt.Fprintln(cmd.OutOrStdout(), "removed")
				return nil
			})
		},
	}
}

func vpnControlCmd(action, short, alias string) *cobra.Command {
	var services bool
	c := &cobra.Command{
		Use: action + " <name>", Short: short, Aliases: []string{alias}, Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withClientTimeout(cmd, vpnTimeout, func(ctx context.Context, cl emxv1.DaemonClient) error {
				if action != "stop" {
					fmt.Fprintf(cmd.ErrOrStderr(), "connecting %s…\n", args[0])
				}
				v, err := cl.VpnControl(ctx, &emxv1.VpnControlRequest{Name: args[0], Action: action, Services: services})
				if err != nil {
					return err
				}
				fmt.Fprintln(cmd.OutOrStdout(), vpnLine(v))
				return nil
			})
		},
	}
	if action == "restart" {
		c.Flags().BoolVar(&services, "services", false,
			"restart the daemons behind it too (strongSwan and xl2tpd); drops every other tunnel on them")
	}
	return c
}

// vpnState is a VPN's state with what matters about it.
func vpnState(v *emxv1.VpnInfo) string {
	switch {
	case v.State == "connected" && v.DefaultRoute:
		return "connected, holds the server's default route (restart it to fix)"
	case v.State == "connected" && !v.WantUp:
		return "connected (not kept up)"
	case v.State == "retrying" && v.RetrySec > 0:
		return fmt.Sprintf("down, retrying in %ds", v.RetrySec)
	case v.State == "retrying":
		return "down, retrying"
	}
	return v.State
}

func vpnLine(v *emxv1.VpnInfo) string {
	s := v.Name + ": " + vpnState(v)
	if v.Iface != "" {
		s += fmt.Sprintf(" on %s (%s)", v.Iface, v.Addr)
	}
	if v.Error != "" {
		s += " — " + v.Error
	}
	return s
}

func printVPNs(out io.Writer, vpns []*emxv1.VpnInfo) {
	if len(vpns) == 0 {
		fmt.Fprintln(out, "no VPNs added; see `emx vpn find`")
		return
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tSTATE\tINTERFACE\tADDRESS\tFOR\tUSES")
	for _, v := range vpns {
		up := "-"
		if v.Since > 0 {
			up = time.Since(time.Unix(v.Since, 0)).Round(time.Second).String()
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", v.Name, vpnState(v), firstNonEmpty(v.Iface, "-"), firstNonEmpty(v.Addr, "-"), up, v.Detail)
	}
	tw.Flush()
	for _, v := range vpns {
		if v.Error != "" {
			fmt.Fprintf(out, "\n%s: %s\n", v.Name, v.Error)
		}
	}
}

// ---- menu ------------------------------------------------------------------

func (s *menuSession) vpnMenu() {
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		reply, err := s.c.VpnList(ctx, &emxv1.Empty{})
		cancel()
		if err != nil {
			notify("error: %v", err)
			return
		}
		var items []selectItem
		for _, v := range reply.Vpns {
			desc := vpnState(v)
			if v.Iface != "" {
				desc += " · " + v.Iface + " " + v.Addr
			}
			items = append(items, selectItem{v.Name, desc})
		}
		items = append(items, selectItem{"+ Add a VPN", "from this server's configuration"}, selectItem{"← Back", ""})
		i, ok := runSelect("VPNs", items)
		switch {
		case !ok || i == len(items)-1:
			return
		case i == len(items)-2:
			s.vpnAdd()
		default:
			s.vpnActions(reply.Vpns[i])
		}
	}
}

func (s *menuSession) vpnAdd() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	reply, err := s.c.VpnCandidates(ctx, &emxv1.Empty{})
	if err != nil {
		notify("error: %v", err)
		return
	}
	var items []selectItem
	for _, c := range reply.Candidates {
		items = append(items, selectItem{c.Name, c.Note + " · " + c.Detail})
	}
	items = append(items, selectItem{"Cisco AnyConnect…", "from an openconnect config file"}, selectItem{"← Back", ""})
	i, ok := runSelect("Configured on this server", items)
	if !ok || i == len(items)-1 {
		return
	}
	req := &emxv1.VpnAddRequest{}
	if i < len(reply.Candidates) {
		req.From = reply.Candidates[i].Name
	} else {
		if req.Openconnect, ok = runInput("Full path of the config file", ""); !ok || req.Openconnect == "" {
			return
		}
		if req.Name, ok = runInput("Name", "anyconnect"); !ok || req.Name == "" {
			return
		}
		if req.Password, err = promptVPNPassword(); err != nil {
			notify("error: %v", err)
			return
		}
	}
	// A new deadline: typing isn't the daemon's time.
	actx, acancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer acancel()
	v, err := s.c.VpnAdd(actx, req)
	if err != nil {
		notify("error: %v", err)
		return
	}
	notify("added %s", v.Name)
	if i, ok := runSelect("Connect "+v.Name+" now?", []selectItem{
		{"Connect", "adds an interface; this server's own traffic stays where it is"}, {"Later", ""},
	}); !ok || i != 0 {
		return
	}
	if s.vpnControl(&emxv1.VpnControlRequest{Name: v.Name, Action: "start"}) {
		s.vpnUse(v.Name)
	}
}

// vpnControl starts, stops or restarts a VPN and says how it went.
func (s *menuSession) vpnControl(req *emxv1.VpnControlRequest) bool {
	notify("%s %s…", req.Action, req.Name)
	ctx, cancel := context.WithTimeout(context.Background(), vpnTimeout)
	defer cancel()
	v, err := s.c.VpnControl(ctx, req)
	if err != nil {
		notify("error: %v", err)
		return false
	}
	notify("%s", vpnLine(v))
	return true
}

// vpnUse sends traffic out through a VPN: an entry's, or whole inbounds'.
func (s *menuSession) vpnUse(name string) {
	i, ok := runSelect("What should use "+name+"?", []selectItem{
		{"An entry", "reach its server through the VPN, with the best IP found"},
		{"Inbounds", "their traffic leaves from the VPN's own address"},
		{"Nothing yet", ""},
	})
	if !ok || i == 2 {
		return
	}
	if i == 0 {
		s.bestRoute(nil, "vpn:"+name)
		return
	}
	ctx, cancel := call()
	reply, err := s.c.InboundList(ctx, &emxv1.Empty{})
	cancel()
	if err != nil {
		notify("error: %v", err)
		return
	}
	if len(reply.Inbounds) == 0 {
		notify("no inbounds yet")
		return
	}
	target := "vpn:" + name
	var items []selectItem
	var on []bool
	for _, in := range reply.Inbounds {
		items = append(items, selectItem{in.Name, "now → " + in.Target})
		on = append(on, in.Target == target)
	}
	now, ok := runMultiSelect("Inbounds that leave by "+name, items, on)
	if !ok {
		return
	}
	for k, in := range reply.Inbounds {
		to := target
		switch {
		case now[k] == on[k]:
			continue
		case !now[k]:
			to = "direct"
		}
		ctx, cancel := call()
		_, err := s.c.InboundSetTarget(ctx, &emxv1.InboundTargetRequest{Id: in.Id, Target: to})
		cancel()
		if err != nil {
			notify("%s: %v", in.Name, err)
			continue
		}
		notify("%s → %s", in.Name, to)
	}
}

// vpnActions stays on one VPN until the user goes back.
func (s *menuSession) vpnActions(v *emxv1.VpnInfo) {
	for {
		type action struct {
			selectItem
			do func() (leave bool)
		}
		control := func(verb string, services bool) func() bool {
			return func() bool {
				s.vpnControl(&emxv1.VpnControlRequest{Name: v.Name, Action: verb, Services: services})
				return false
			}
		}
		var acts []action
		if v.State == "connected" {
			acts = append(acts, action{selectItem{"Use it for…", "an entry or inbounds"}, func() bool { s.vpnUse(v.Name); return false }})
		}
		if v.State != "connected" || !v.WantUp {
			acts = append(acts, action{selectItem{"Start", "connect and keep connected"}, control("start", false)})
		}
		acts = append(acts,
			action{selectItem{"Restart", "disconnect and connect again"}, control("restart", false)})
		if v.Kind == "l2tp" {
			acts = append(acts, action{selectItem{"Restart with its services", "for stuck daemons; drops other tunnels on them"}, control("restart", true)})
		}
		if v.WantUp || v.State == "connected" {
			acts = append(acts, action{selectItem{"Stop", "disconnect; what leaves by it is blocked"}, control("stop", false)})
		}
		if v.Kind == "openconnect" {
			acts = append(acts, action{selectItem{"Change password", ""}, func() bool { s.vpnPassword(v.Name); return false }})
		}
		acts = append(acts, action{selectItem{"Remove", "forget it and undo emx's changes to its configuration"}, func() bool { return s.vpnRemove(v.Name) }},
			action{selectItem{"← Back", ""}, func() bool { return true }})
		items := make([]selectItem, len(acts))
		for i, a := range acts {
			items[i] = a.selectItem
		}
		i, ok := runSelect(vpnLine(v), items)
		if !ok || acts[i].do() {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		reply, err := s.c.VpnList(ctx, &emxv1.Empty{})
		cancel()
		if err != nil {
			notify("error: %v", err)
			return
		}
		k := slices.IndexFunc(reply.Vpns, func(x *emxv1.VpnInfo) bool { return x.Name == v.Name })
		if k < 0 {
			return
		}
		v = reply.Vpns[k]
	}
}

func (s *menuSession) vpnPassword(name string) {
	pass, err := promptVPNPassword()
	if err == nil {
		ctx, cancel := call()
		defer cancel()
		_, err = s.c.VpnSetPassword(ctx, &emxv1.VpnPasswordRequest{Name: name, Password: pass})
	}
	if err != nil {
		notify("error: %v", err)
		return
	}
	notify("saved; used from the next connection")
}

func (s *menuSession) vpnRemove(name string) bool {
	if !confirm("Remove VPN " + name + "?") {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), vpnTimeout)
	defer cancel()
	if _, err := s.c.VpnRemove(ctx, &emxv1.VpnNameRequest{Name: name}); err != nil {
		notify("error: %v", err)
		return false
	}
	notify("removed %s", name)
	return true
}

// pickVPN asks for one of the VPNs, as a vpn:NAME target; "" = none chosen.
func (s *menuSession) pickVPN() string {
	ctx, cancel := call()
	reply, err := s.c.VpnList(ctx, &emxv1.Empty{})
	cancel()
	if err != nil {
		notify("error: %v", err)
		return ""
	}
	if len(reply.Vpns) == 0 {
		if i, ok := runSelect("No VPNs yet", []selectItem{{"+ Add a VPN", ""}, {"← Back", ""}}); ok && i == 0 {
			s.vpnAdd()
		}
		return ""
	}
	var items []selectItem
	for _, v := range reply.Vpns {
		items = append(items, selectItem{v.Name, vpnState(v)})
	}
	i, ok := runSelect("VPN", append(items, selectItem{"← Back", ""}))
	if !ok || i == len(reply.Vpns) {
		return ""
	}
	v := reply.Vpns[i]
	if v.State != "connected" {
		if k, ok := runSelect(v.Name+" is "+vpnState(v), []selectItem{{"Connect it now", ""}, {"Leave it", "what uses it is blocked until it is connected"}}); ok && k == 0 {
			s.vpnControl(&emxv1.VpnControlRequest{Name: v.Name, Action: "start"})
		}
	}
	return "vpn:" + v.Name
}

// entryVia is the menu flow that chooses how an entry's server is reached.
func (s *menuSession) entryVia(e *emxv1.EntryInfo) {
	i, ok := runSelect(e.Name+" leaves by "+viaLabel(e.Via), []selectItem{
		{"Default route", "this server's normal connection"},
		{"VPN…", "blocked while the VPN is down"},
		{"Network interface…", "blocked while it is missing"},
		{"← Back", ""},
	})
	if !ok || i == 3 {
		return
	}
	via := "none"
	switch i {
	case 1:
		via = s.pickVPN()
	case 2:
		via = s.pickInterface()
	}
	if via == "" {
		return
	}
	ctx, cancel := call()
	defer cancel()
	reply, err := s.c.EntrySetVia(ctx, &emxv1.EntryViaRequest{Id: e.Id, Via: via})
	if err != nil {
		notify("error: %v", err)
		return
	}
	notify("%s now leaves by %s", e.Name, viaLabel(reply.Entry.Via))
}
