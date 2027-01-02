package main

import (
	"context"
	"fmt"
	"strings"

	emxv1 "github.com/ehsan200/em-xray/api/emxv1"
	"github.com/ehsan200/em-xray/core/xray"
	"github.com/spf13/cobra"
)

// inboundFrontCmd tells emx about an HTTPS proxy of the user's own.
func inboundFrontCmd() *cobra.Command {
	var addr, path string
	c := &cobra.Command{
		Use:   "front <id> <domain>|off",
		Short: "clients reach this inbound through your own Caddy or nginx",
		Long: "For an inbound behind an HTTPS proxy that emx doesn't manage. The links then\n" +
			"point at the proxy: its address, its port and the domain on its certificate.\n" +
			"emx prints what to add to the Caddyfile and never touches that Caddy.\n\n" +
			"  emx in front 2 x.example.com                       dial the domain, port 443\n" +
			"  emx in front 2 x.example.com --addr 203.0.113.10   dial an IP, with that domain's certificate\n" +
			"  emx in front 2 off",
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parseID(args[0])
			if err != nil {
				return err
			}
			host := args[1]
			if host == "off" {
				host = ""
			}
			front, err := parseFront(host, addr)
			if err != nil {
				return err
			}
			return withClient(cmd, func(ctx context.Context, cl emxv1.DaemonClient) error {
				reply, err := cl.InboundSetFront(ctx, &emxv1.InboundFrontRequest{Id: id, Front: front, Path: path})
				if err != nil {
					return err
				}
				printInboundVerb(cmd.OutOrStdout(), "updated", reply.Inbound, true)
				return nil
			})
		},
	}
	c.Flags().StringVar(&addr, "addr", "", "IP[:PORT] clients dial (default: the domain, port 443)")
	c.Flags().StringVar(&path, "path", "", "path the proxy passes on (default: keep the current one)")
	return c
}

// parseFront builds a front from a domain, which may carry a port, and the
// optional address to dial instead. It returns nil when host is empty.
func parseFront(host, addr string) (*emxv1.Front, error) {
	if strings.TrimSpace(host) == "" {
		if addr != "" {
			return nil, fmt.Errorf("the proxy's domain is required along with its address")
		}
		return nil, nil
	}
	h, port, err := xray.SplitFrontAddr(host)
	if err != nil {
		return nil, err
	}
	f := &emxv1.Front{Host: h, Port: int32(port)}
	if strings.TrimSpace(addr) != "" {
		a, p, err := xray.SplitFrontAddr(addr)
		if err != nil {
			return nil, err
		}
		f.Addr = a
		if p != 0 {
			f.Port = int32(p)
		}
	}
	return f, nil
}

func indent(s string) string { return "  " + strings.ReplaceAll(s, "\n", "\n  ") }

// showCaddyBlock prints what the user's own proxy needs for an inbound behind it.
func showCaddyBlock(in *emxv1.InboundInfo) {
	if in.CaddyBlock == "" {
		return
	}
	fmt.Printf("\nIn YOUR Caddyfile (the last Caddy before emx), inside its site block, add this and reload Caddy:\n\n%s\n\n"+
		"  Skip it if that site already passes %s on to this port. Don't strip the path (no handle_path).\n",
		indent(in.CaddyBlock), in.Path)
}

// askOwnProxy asks for the parts of a front.
func askOwnProxy(cur *emxv1.Front) (*emxv1.Front, bool) {
	for {
		host, ok := runInput("Domain on your Caddy's certificate (for example x.example.com)", cur.GetHost())
		if !ok {
			return nil, false
		}
		if host == "" {
			notify("needed: the other side checks the certificate against it")
			continue
		}
		addr, ok := runInput("IP or IP:PORT to dial for it (blank = the domain itself, port 443)", cur.GetAddr())
		if !ok {
			return nil, false
		}
		f, err := parseFront(host, addr)
		if err != nil {
			notify("%v", err)
			continue
		}
		return f, true
	}
}
