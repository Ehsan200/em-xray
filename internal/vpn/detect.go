// Package vpn drives VPN tunnels that are already configured on this box:
// L2TP over IPsec (strongSwan + xl2tpd), OpenVPN units and openconnect config
// files. It starts, stops and watches them and says which network interface
// each one is on, and keeps them from touching the server's routes (routes.go).
package vpn

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// Tunnel kinds.
const (
	KindL2TP    = "l2tp"
	KindOpenVPN = "openvpn"
)

// Tunnel names the pieces of one configured VPN.
type Tunnel struct {
	Kind      string
	IPsecConn string // l2tp: conn in ipsec.conf
	LAC       string // l2tp: [lac NAME] in xl2tpd.conf
	Unit      string // openvpn, openconnect: systemd unit
	Config    string // openconnect: its config file
}

// Candidate is a tunnel found in this box's configuration.
type Candidate struct {
	Name string
	Tunnel
	Note string
}

// partRe is what a conn, LAC or unit name may be made of. They end up in
// command arguments and xl2tpd's control pipe, where a space or newline would
// start another argument or command.
var partRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.@:\\-]*$`)

// Validate checks a tunnel's fields.
func (t Tunnel) Validate() error {
	parts := []string{t.Unit}
	switch t.Kind {
	case KindL2TP:
		parts = []string{t.IPsecConn, t.LAC}
	case KindOpenVPN:
	case KindOpenConnect:
		if !configRe.MatchString(t.Config) {
			return fmt.Errorf("bad VPN config path %q", t.Config)
		}
		// emx writes and deletes this unit, so it must not be anyone else's.
		if !strings.HasPrefix(t.Unit, "emx-vpn-") || !strings.HasSuffix(t.Unit, ".service") {
			return fmt.Errorf("%q is not a unit of emx's", t.Unit)
		}
	default:
		return fmt.Errorf("unknown VPN kind %q", t.Kind)
	}
	for _, p := range parts {
		if !partRe.MatchString(p) {
			return fmt.Errorf("bad VPN name %q", p)
		}
	}
	return nil
}

// Describe is the tunnel in a few words, for listings.
func (t Tunnel) Describe() string {
	switch t.Kind {
	case KindOpenVPN:
		return t.Unit
	case KindOpenConnect:
		return "openconnect " + t.Config
	}
	return fmt.Sprintf("ipsec %s + l2tp %s", t.IPsecConn, t.LAC)
}

// section is one named block of a config file.
type section struct {
	name string
	kv   map[string]string
}

// parseIPsecConf returns the conn sections of an ipsec.conf: unindented
// headers, indented key=value lines.
func parseIPsecConf(text string) []section {
	var out []section
	in := false
	for _, raw := range strings.Split(text, "\n") {
		line, _, _ := strings.Cut(raw, "#")
		if strings.TrimSpace(line) == "" {
			continue
		}
		if line[0] != ' ' && line[0] != '\t' {
			f := strings.Fields(line)
			if in = len(f) == 2 && f[0] == "conn"; in {
				out = append(out, section{f[1], map[string]string{}})
			}
			continue
		}
		if k, v, ok := strings.Cut(line, "="); in && ok {
			out[len(out)-1].kv[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return out
}

// parseLACs returns the [lac NAME] sections of an xl2tpd.conf.
func parseLACs(text string) []section {
	var out []section
	in := false
	for _, line := range strings.Split(text, "\n") {
		line, _, _ = strings.Cut(line, ";")
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			f := strings.Fields(strings.Trim(line, "[]"))
			if in = len(f) == 2 && strings.EqualFold(f[0], "lac"); in {
				out = append(out, section{f[1], map[string]string{}})
			}
			continue
		}
		if k, v, ok := strings.Cut(line, "="); in && ok {
			out[len(out)-1].kv[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
		}
	}
	return out
}

func (h *Host) path(p string) string { return filepath.Join(h.Root, p) }

func (h *Host) read(p string) string {
	b, _ := os.ReadFile(h.path(p))
	return string(b)
}

const (
	ipsecConf  = "/etc/ipsec.conf"
	xl2tpdConf = "/etc/xl2tpd/xl2tpd.conf"
)

// lac returns the named LAC's settings.
func (h *Host) lac(name string) (map[string]string, bool) {
	for _, s := range parseLACs(h.read(xl2tpdConf)) {
		if s.name == name {
			return s.kv, true
		}
	}
	return nil, false
}

// lnsHost is the server a LAC dials, without a port.
func lnsHost(lac map[string]string) string {
	s := lac["lns"]
	if host, _, err := net.SplitHostPort(s); err == nil {
		return host
	}
	return s
}

// Candidates lists the tunnels configured on this box that emx can drive.
func (h *Host) Candidates(ctx context.Context) []Candidate {
	var out []Candidate
	add := func(c Candidate) {
		if c.Validate() == nil {
			out = append(out, c)
		}
	}
	conns := parseIPsecConf(h.read(ipsecConf))
	for _, lac := range parseLACs(h.read(xl2tpdConf)) {
		for _, c := range conns {
			if c.kv["right"] != "" && c.kv["right"] == lnsHost(lac.kv) {
				add(Candidate{Name: c.name, Tunnel: Tunnel{Kind: KindL2TP, IPsecConn: c.name, LAC: lac.name},
					Note: "L2TP/IPsec to " + lnsHost(lac.kv)})
			}
		}
	}

	for _, d := range openvpnDirs {
		files, _ := filepath.Glob(h.path(d.dir) + "/*.conf")
		slices.Sort(files)
		for _, f := range files {
			name := strings.TrimSuffix(filepath.Base(f), ".conf")
			add(Candidate{Name: name + d.suffix, Tunnel: Tunnel{Kind: KindOpenVPN, Unit: d.unit + "@" + name + ".service"}, Note: d.note})
		}
	}
	// Hand-written units don't follow the template names.
	units, _ := h.run(ctx, queryTimeout, "systemctl", "list-units", "--type=service", "--all", "--plain", "--no-legend", "openvpn*")
	for _, line := range strings.Split(units, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || f[0] == "openvpn.service" || !strings.HasSuffix(f[0], ".service") ||
			slices.ContainsFunc(out, func(c Candidate) bool { return c.Unit == f[0] }) {
			continue
		}
		name := strings.TrimSuffix(f[0], ".service")
		if _, inst, ok := strings.Cut(name, "@"); ok {
			name = inst
		}
		add(Candidate{Name: name, Tunnel: Tunnel{Kind: KindOpenVPN, Unit: f[0]}, Note: "OpenVPN"})
	}
	return out
}

// openvpnDirs maps the packaged unit templates to their config directories.
var openvpnDirs = []struct{ dir, unit, suffix, note string }{
	{"/etc/openvpn/client", "openvpn-client", "", "OpenVPN client"},
	{"/etc/openvpn", "openvpn", "", "OpenVPN"},
	{"/etc/openvpn/server", "openvpn-server", "-server", "OpenVPN server"},
}

// openvpnDev returns the fixed device an OpenVPN config asks for ("dev tun0"),
// "" when it leaves the number to the kernel.
func (h *Host) openvpnDev(unit string) string {
	conf, _ := h.openvpnConf(unit)
	for _, line := range strings.Split(conf, "\n") {
		if f := strings.Fields(line); len(f) >= 2 && f[0] == "dev" && f[1] != "tun" && f[1] != "tap" {
			return f[1]
		}
	}
	return ""
}
