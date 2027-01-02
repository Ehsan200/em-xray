package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	emxv1 "github.com/ehsan200/em-xray/api/emxv1"
	"github.com/spf13/cobra"
)

func inboundCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "in",
		Short: "manage server inbounds (vless/vmess/socks listeners)",
		RunE:  func(cmd *cobra.Command, _ []string) error { return runMenu(cmd, "in") },
	}
	c.AddCommand(inboundAddCmd(), inboundListCmd(), inboundRemoveCmd(),
		inboundDuplicateCmd(), inboundEditCmd(), inboundQRCmd(), inboundUserCmd(),
		inboundTargetCmd(), inboundFrontCmd(), interfacesCmd(), inboundEnableCmd(true), inboundEnableCmd(false))
	return c
}

// inboundTargetCmd points an inbound at a new egress, live.
func inboundTargetCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "target <id> <master:NAME|xray:NAME|vpn:NAME|iface:NAME|direct>",
		Short:   "change where an inbound's traffic egresses (applies live)",
		Aliases: []string{"set-target", "retarget"},
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parseID(args[0])
			if err != nil {
				return err
			}
			return withClient(cmd, func(ctx context.Context, cl emxv1.DaemonClient) error {
				reply, err := cl.InboundSetTarget(ctx, &emxv1.InboundTargetRequest{Id: id, Target: args[1]})
				if err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "%s → %s\n", reply.Inbound.Name, reply.Inbound.Target)
				return nil
			})
		},
	}
}

// inboundEnableCmd turns an inbound off without removing it, or back on.
func inboundEnableCmd(enable bool) *cobra.Command {
	use, short := "enable <id>", "serve a disabled inbound again (same port, keys and links)"
	if !enable {
		use, short = "disable <id>", "stop serving an inbound without removing it (config, keys and users kept)"
	}
	return &cobra.Command{
		Use: use, Short: short, Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parseID(args[0])
			if err != nil {
				return err
			}
			return withClient(cmd, func(ctx context.Context, cl emxv1.DaemonClient) error {
				reply, err := cl.InboundSetEnabled(ctx, &emxv1.SetEnabledRequest{Id: id, Enabled: enable})
				if err != nil {
					return err
				}
				out := cmd.OutOrStdout()
				if enable {
					fmt.Fprintf(out, "enabled %s\n", reply.Inbound.Name)
				} else {
					fmt.Fprintf(out, "disabled %s — config kept; `emx in enable %d` brings it back\n", reply.Inbound.Name, id)
				}
				if isCaddyInboundInfo(reply.Inbound) {
					return maybeApplyCaddy(cmd)
				}
				return nil
			})
		},
	}
}

// interfacesCmd lists the server's network interfaces (iface:NAME targets).
func interfacesCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "interfaces",
		Short:   "list this server's network interfaces (for --to iface:NAME)",
		Aliases: []string{"ifaces", "if"},
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return withClient(cmd, func(ctx context.Context, cl emxv1.DaemonClient) error {
				reply, err := cl.Interfaces(ctx, &emxv1.Empty{})
				if err != nil {
					return err
				}
				tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
				fmt.Fprintln(tw, "INTERFACE\tSTATE\tADDRESSES")
				for _, ifc := range reply.Interfaces {
					fmt.Fprintf(tw, "%s\t%s\t%s\n", ifc.Name, ifaceState(ifc), strings.Join(ifc.Addrs, " "))
				}
				return tw.Flush()
			})
		},
	}
}

func ifaceState(ifc *emxv1.NetInterface) string {
	switch {
	case ifc.Loopback:
		return "loopback"
	case ifc.Up:
		return "up"
	}
	return "down"
}

func inboundDuplicateCmd() *cobra.Command {
	return &cobra.Command{
		Use: "duplicate <id> [new-name]", Short: "clone an inbound (fresh keys + endpoint)",
		Aliases: []string{"dup", "copy"}, Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parseID(args[0])
			if err != nil {
				return err
			}
			name := ""
			if len(args) == 2 {
				name = args[1]
			}
			return withClient(cmd, func(ctx context.Context, cl emxv1.DaemonClient) error {
				reply, err := cl.InboundDuplicate(ctx, &emxv1.DuplicateRequest{Id: id, NewName: name})
				if err != nil {
					return err
				}
				printInbound(cmd.OutOrStdout(), reply.Inbound, true)
				if isCaddyInboundInfo(reply.Inbound) {
					return maybeApplyCaddy(cmd)
				}
				return nil
			})
		},
	}
}

func inboundEditCmd() *cobra.Command {
	return &cobra.Command{
		Use: "edit <id>", Short: "edit an inbound's JSON in $EDITOR (blank keys regenerate on save)",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parseID(args[0])
			if err != nil {
				return err
			}
			caddy := false
			saved, err := editStored(cmd,
				func(ctx context.Context, cl emxv1.DaemonClient) (*emxv1.ConfigReply, error) {
					return cl.InboundGetConfig(ctx, &emxv1.IdRequest{Id: id})
				},
				func(ctx context.Context, cl emxv1.DaemonClient, before, edited string) error {
					reply, err := cl.InboundSetConfig(ctx, &emxv1.SetConfigRequest{Id: id, Json: edited})
					if err != nil {
						return err
					}
					printInboundVerb(cmd.OutOrStdout(), "updated", reply.Inbound, true)
					caddy = isCaddyInboundJSON(before) || isCaddyInboundInfo(reply.Inbound)
					return nil
				})
			if err != nil || !saved || !caddy {
				return err
			}
			return maybeApplyCaddy(cmd)
		},
	}
}

func inboundAddCmd() *cobra.Command {
	var template, target, host, domain, path, email, xhttpMode, front, frontAddr string
	var port int
	c := &cobra.Command{
		Use:   "add [name]",
		Short: "create a server inbound (auto-generates keys, prints the client link)",
		Long: "Create a server listener. Everything is auto-generated — run `emx in add myserver`\n" +
			"for an instant vless-reality server, or `emx in add` for a step-by-step wizard.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := ""
			if len(args) == 1 {
				name = args[0]
			}
			// Wizard: fill blanks interactively when a name wasn't given and we
			// have a terminal. With a name + flags, run non-interactively.
			if name == "" {
				in := bufio.NewReader(os.Stdin)
				out := cmd.OutOrStdout()
				name = ask(in, out, "name", "")
				if name == "" {
					return fmt.Errorf("name is required")
				}
				template = ask(in, out, "template", firstNonEmpty(template, "vless-reality"))
				target = ask(in, out, "target (master:NAME | xray:NAME | vpn:NAME | iface:NAME | direct)", firstNonEmpty(target, "direct"))
				host = ask(in, out, "public host/IP for the client link (optional)", host)
			}
			if target == "" {
				target = "direct"
			}
			if domain != "" {
				if host != "" && host != domain {
					return fmt.Errorf("--host and --domain disagree")
				}
				host = domain
			}

			fr, err := parseFront(front, frontAddr)
			if err != nil {
				return err
			}

			ctx, cancel := context.WithTimeout(cmd.Context(), 5*time.Second)
			defer cancel()
			client, conn, err := dialReady(ctx)
			if err != nil {
				return errDaemon(err)
			}
			defer conn.Close()
			reply, err := client.InboundAdd(ctx, &emxv1.InboundAddRequest{
				Name: name, Template: template, Target: target, PublicHost: host, Port: int32(port),
				Path: path, Email: email, XhttpMode: xhttpMode, Front: fr,
			})
			if err != nil {
				return err
			}
			printInbound(cmd.OutOrStdout(), reply.Inbound, true)
			if isCaddyInboundInfo(reply.Inbound) {
				return maybeApplyCaddy(cmd)
			}
			return nil
		},
	}
	c.Flags().StringVarP(&template, "template", "t", "", "template name (default vless-reality; see: emx template ls)")
	c.Flags().StringVar(&target, "to", "", "egress target: master:NAME | xray:NAME | vpn:NAME (see `emx vpn ls`) | iface:NAME (a network interface, see `emx in interfaces`) | reverse:NAME | tunnel (see `emx reverse --help`) | direct")
	c.Flags().StringVar(&host, "host", "", "public host/IP clients dial (for the share link)")
	c.Flags().StringVar(&domain, "domain", "", "public domain for Caddy and the client link")
	c.Flags().StringVar(&front, "front", "", "domain of your own HTTPS proxy in front of this inbound (see `emx in front --help`)")
	c.Flags().StringVar(&frontAddr, "front-addr", "", "IP[:PORT] clients dial to reach that proxy (default: its domain, port 443)")
	c.Flags().IntVar(&port, "port", 0, "listen port (0 = auto-assign)")
	c.Flags().StringVar(&path, "path", "", "transport path (Caddy/XHTTP: blank generates a random path)")
	c.Flags().StringVar(&email, "email", "", "primary client's xray stats email")
	c.Flags().StringVar(&xhttpMode, "xhttp-mode", "", "XHTTP mode: auto | packet-up | stream-up | stream-one")
	return c
}

func inboundListCmd() *cobra.Command {
	var links bool
	c := &cobra.Command{
		Use:     "ls",
		Short:   "list inbounds (with client share links)",
		Aliases: []string{"list"},
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), 3*time.Second)
			defer cancel()
			client, conn, err := dialReady(ctx)
			if err != nil {
				return errDaemon(err)
			}
			defer conn.Close()
			reply, err := client.InboundList(ctx, &emxv1.Empty{})
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tNAME\tPROTO\tENDPOINT\tSECURITY\tTARGET\tENABLED")
			direct := 0
			for _, in := range reply.Inbounds {
				// A direct target is the one egress that reveals this server's own
				// IP. Mark it in the listing so it is never a silent surprise.
				target := in.Target
				if isDirectTarget(target) {
					target += "  ⚠ this server's IP"
					if in.Enabled {
						direct++
					}
				}
				endpoint := fmt.Sprintf(":%d", in.Port)
				if in.Listen != "" && in.Port == 0 {
					endpoint = in.Listen
				}
				fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\t%v\n", in.Id, in.Name, in.Protocol, endpoint, in.Security, target, in.Enabled)
			}
			tw.Flush()
			if direct > 0 {
				fmt.Fprintf(out, "\n⚠ %d enabled inbound(s) egress from this server's own IP (target: direct).\n", direct)
			}
			if links {
				fmt.Fprintln(out)
				for _, in := range reply.Inbounds {
					if in.ShareLink != "" {
						fmt.Fprintf(out, "%s:\n  %s\n", in.Name, in.ShareLink)
					}
					if needsHost(in) {
						fmt.Fprintf(out, "  (public IP not detected: run `emx in edit %d` and set \"PublicHost\")\n", in.Id)
					}
				}
			}
			return nil
		},
	}
	c.Flags().BoolVar(&links, "links", false, "also print client share links")
	return c
}

// isDirectTarget reports whether an inbound's target egresses straight off this
// box. Blank is the legacy spelling of "direct" and means the same thing.
func isDirectTarget(target string) bool {
	t := strings.TrimSpace(target)
	return t == "" || t == "direct"
}

func inboundRemoveCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "rm <id>",
		Short:   "remove an inbound",
		Aliases: []string{"remove", "del"},
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := strconv.ParseUint(args[0], 10, 32)
			if err != nil {
				return fmt.Errorf("bad id %q", args[0])
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), 5*time.Second)
			defer cancel()
			client, conn, err := dialReady(ctx)
			if err != nil {
				return errDaemon(err)
			}
			defer conn.Close()
			managed := false
			if list, listErr := client.InboundList(ctx, &emxv1.Empty{}); listErr == nil {
				for _, in := range list.Inbounds {
					if in.Id == uint32(id) {
						managed = isCaddyInboundInfo(in)
						break
					}
				}
			}
			if _, err := client.InboundRemove(ctx, &emxv1.IdRequest{Id: uint32(id)}); err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), "removed")
			if managed {
				return maybeApplyCaddy(cmd)
			}
			return nil
		},
	}
}

func printInbound(w interface{ Write([]byte) (int, error) }, in *emxv1.InboundInfo, withLink bool) {
	printInboundVerb(w, "added", in, withLink)
}

func printInboundVerb(w interface{ Write([]byte) (int, error) }, verb string, in *emxv1.InboundInfo, withLink bool) {
	endpoint := fmt.Sprintf(":%d", in.Port)
	if in.Listen != "" && in.Port == 0 {
		endpoint = in.Listen
	}
	fmt.Fprintf(w, "%s inbound %q (id %d): %s on %s → %s\n", verb, in.Name, in.Id, in.Protocol, endpoint, in.Target)
	if withLink && in.ShareLink != "" {
		fmt.Fprintf(w, "\nclient link:\n  %s\n", in.ShareLink)
		if in.CaddyBlock != "" {
			fmt.Fprintf(w, "\nin your Caddyfile, inside the site block that leads here:\n%s\n", indent(in.CaddyBlock))
		}
		if in.TgLink != "" {
			fmt.Fprintf(w, "\nTelegram proxy link:\n  %s\n", in.TgLink)
		}
		if needsHost(in) {
			fmt.Fprintf(w, "\n(this server's public IP could not be detected: run `emx in edit %d` and set \"PublicHost\")\n", in.Id)
		}
	}
}

// ask prints "label [def]: " and returns the trimmed input, or def if empty.
func ask(r *bufio.Reader, w interface{ Write([]byte) (int, error) }, label, def string) string {
	if def != "" {
		fmt.Fprintf(w, "%s [%s]: ", label, def)
	} else {
		fmt.Fprintf(w, "%s: ", label)
	}
	line, _ := r.ReadString('\n')
	line = strings.TrimSpace(line)
	if line == "" {
		return def
	}
	return line
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
