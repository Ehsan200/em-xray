package xray

import (
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
)

// A front is an HTTPS proxy of the user's own (Caddy, nginx, a CDN) that emx
// doesn't manage. Clients connect to the front; it holds the certificate, ends
// TLS and passes the requests on to the inbound:
//
//	client → FrontAddr:FrontPort (TLS for FrontHost) → proxy → inbound
//
// The inbound's own port and security then only concern the proxy, so the link
// must not carry them.

// HasFront reports whether clients reach the inbound through a front.
func (in Inbound) HasFront() bool { return in.FrontHost != "" }

// CheckFront normalizes an inbound's front and reports why it can't work.
func CheckFront(in *Inbound) (err error) {
	switch in.Network {
	case "xhttp", "ws", "httpupgrade":
		// A query part ("/ws?ed=2048") is an option for xray, not a path.
		if path, query, has := strings.Cut(in.Path, "?"); !has {
			if in.Path, err = CleanPath(path); err != nil {
				return err
			}
		} else if in.FrontHost != "" {
			return fmt.Errorf("bad path %q: leave out %q behind a proxy", in.Path, "?"+query)
		}
	}
	in.FrontHost, in.FrontAddr = strings.ToLower(strings.TrimSpace(in.FrontHost)), strings.TrimSpace(in.FrontAddr)
	if in.FrontHost == "" {
		in.FrontAddr, in.FrontPort = "", 0
		return nil
	}
	switch in.Protocol {
	case "vless", "vmess", "trojan":
	default:
		return fmt.Errorf("%s can't go through an HTTPS proxy", in.Protocol)
	}
	switch in.Network {
	case "xhttp", "ws", "httpupgrade", "grpc":
	default:
		return fmt.Errorf("an HTTPS proxy can't pass %s on: use xhttp", orDefault(in.Network, "tcp"))
	}
	if in.Security == "reality" {
		return fmt.Errorf("REALITY can't go through an HTTPS proxy, which ends the TLS connection itself")
	}
	if err := checkFrontHost(in.FrontHost); err != nil {
		return err
	}
	if in.FrontAddr != "" {
		if err := checkFrontHost(in.FrontAddr); err != nil {
			return err
		}
	}
	if in.FrontPort < 0 || in.FrontPort > 65535 {
		return fmt.Errorf("bad port %d", in.FrontPort)
	}
	if in.FrontPort == 0 {
		in.FrontPort = 443
	}
	return nil
}

// CleanPath brings a typed path into the form the link, xray and the proxy all
// agree on: one leading slash, no trailing "*" from a Caddy matcher. Characters
// that would end the path in a URL or a Caddyfile are refused.
func CleanPath(p string) (string, error) {
	p = "/" + strings.TrimLeft(strings.TrimSuffix(strings.TrimSpace(p), "*"), "/")
	if strings.ContainsAny(p, " \t\r\n?#*{}\"\\") || strings.Contains(p, "://") || strings.Contains(p, "//") {
		return "", fmt.Errorf("bad path %q: only the part after the domain, for example /api", p)
	}
	return p, nil
}

// SetFrontPath sets a new inbound's path and checks its front. Behind a front an
// unset path becomes random: the proxy may serve other things at "/".
func SetFrontPath(in *Inbound, path string) error {
	if path != "" {
		in.Path = path
	} else if in.HasFront() && in.Network == "xhttp" && in.Path == "/" {
		p, err := NewXHTTPPath()
		if err != nil {
			return err
		}
		in.Path = p
	}
	return CheckFront(in)
}

func checkFrontHost(h string) error {
	if _, err := netip.ParseAddr(h); err == nil {
		return nil
	}
	if h == "" || strings.ContainsAny(h, "/:@?#[] \t") {
		return fmt.Errorf("%q is not a domain or an IP (no https://, no port, no path)", h)
	}
	return nil
}

// SplitFrontAddr reads "HOST", "HOST:PORT" or an IP, as typed by the user. The
// port is 0 when none was given.
func SplitFrontAddr(s string) (host string, port int, err error) {
	s = strings.TrimSpace(s)
	if h, p, e := net.SplitHostPort(s); e == nil {
		if port, err = strconv.Atoi(p); err != nil || port < 1 || port > 65535 {
			return "", 0, fmt.Errorf("bad port %q", p)
		}
		s = h
	}
	return s, port, checkFrontHost(s)
}

// behindFront is the inbound as its clients see it: the front's address, port,
// name and certificate.
func behindFront(in Inbound) (out Inbound, addr string) {
	in.Security, in.TLSCert, in.TLSKey = "tls", "", ""
	in.TLSSNI, in.Host = in.FrontHost, in.FrontHost
	in.Port = in.FrontPort
	if in.Port == 0 {
		in.Port = 443
	}
	// Proxies speak HTTP/1.1 to the server behind them or hold requests back;
	// packet-up is the one mode that survives that.
	if in.Network == "xhttp" && (in.XHTTPMode == "" || in.XHTTPMode == "auto") {
		in.XHTTPMode = "packet-up"
	}
	return in, orDefault(in.FrontAddr, in.FrontHost)
}

// FrontCaddyBlock is the part of a Caddyfile that passes a front's requests on
// to the inbound; host is this server's address as that Caddy reaches it. It
// goes inside the site block the user already has.
func FrontCaddyBlock(in Inbound, host string) string {
	match := strings.TrimSuffix(in.Path, "/") + "/*"
	if in.Network != "xhttp" {
		match = in.Path + "*"
	}
	if in.Network == "grpc" {
		match = "/" + in.Path + "/*"
	}
	if IsUnixInbound(in) {
		return fmt.Sprintf("reverse_proxy %s unix/%s", match, UnixSocketPath(in.Listen))
	}
	if isLoopback(in.Listen) {
		host = in.Listen
	}
	up := net.JoinHostPort(host, strconv.Itoa(in.Port))
	if in.Security != "tls" {
		if in.Network == "grpc" {
			up = "h2c://" + up
		}
		return fmt.Sprintf("reverse_proxy %s %s", match, up)
	}
	return fmt.Sprintf("reverse_proxy %s https://%s {\n\ttransport http {\n\t\ttls_insecure_skip_verify\n\t}\n}", match, up)
}
