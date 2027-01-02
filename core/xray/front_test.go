package xray

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"
)

func frontInbound(t *testing.T, template, path string) *Inbound {
	t.Helper()
	in, err := NewInboundFromTemplate("tun", template, TargetTunnel)
	if err != nil {
		t.Fatal(err)
	}
	in.Port = 38911
	in.FrontHost, in.FrontAddr = "X.example.com", "203.0.113.10"
	if err := SetFrontPath(in, path); err != nil {
		t.Fatal(err)
	}
	return in
}

// The link of an inbound behind the user's own proxy must describe the proxy,
// never the inbound's port, security or self-signed certificate.
func TestFrontLink(t *testing.T) {
	for _, template := range []string{TunnelProxy, TunnelTLS} {
		in := frontInbound(t, template, "api/*")
		u, err := url.Parse(ShareLink(*in, "198.51.100.1"))
		if err != nil {
			t.Fatal(err)
		}
		q := u.Query()
		if u.Host != "203.0.113.10:443" || u.User.Username() != in.UUID {
			t.Errorf("%s: %s", template, u)
		}
		for k, want := range map[string]string{
			"security": "tls", "sni": "x.example.com", "host": "x.example.com", "path": "/api/",
			"mode": "packet-up", "alpn": "h2", "pcs": "", "allowInsecure": "",
		} {
			if q.Get(k) != want {
				t.Errorf("%s: %s = %q, want %q", template, k, q.Get(k), want)
			}
		}
		pl, err := ParseLink(u.String())
		if err != nil || CheckReverseOutbound(string(pl.Outbound)) != nil {
			t.Errorf("%s: the external server refuses the link: %v", template, err)
		}
	}
}

func TestFrontVMessLink(t *testing.T) {
	in := frontInbound(t, "vmess-tls-ws", "/ws")
	raw, _ := decodeB64(strings.TrimPrefix(ShareLink(*in, "198.51.100.1"), "vmess://"))
	var vm map[string]any
	if err := json.Unmarshal(raw, &vm); err != nil {
		t.Fatal(err)
	}
	if vm["add"] != "203.0.113.10" || vm["port"] != "443" || vm["sni"] != "x.example.com" || vm["pcs"] != nil || vm["allowInsecure"] != false {
		t.Errorf("%v", vm)
	}
}

func TestFrontCaddyBlock(t *testing.T) {
	if got := FrontCaddyBlock(*frontInbound(t, TunnelProxy, "/api"), "198.51.100.1"); got != "reverse_proxy /api/* 127.0.0.1:38911" {
		t.Errorf("same server: %s", got)
	}
	got := FrontCaddyBlock(*frontInbound(t, TunnelTLS, "/api/"), "198.51.100.1")
	if !strings.HasPrefix(got, "reverse_proxy /api/* https://198.51.100.1:38911 {") || !strings.Contains(got, "tls_insecure_skip_verify") {
		t.Errorf("another machine: %s", got)
	}
}

func TestFrontPaths(t *testing.T) {
	for in, want := range map[string]string{
		"/api": "/api", "api": "/api", "/api/": "/api/", "/api/*": "/api/", " /api ": "/api", "": "/", "/": "/",
	} {
		if got, err := CleanPath(in); err != nil || got != want {
			t.Errorf("CleanPath(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"/a b", "/a?x=1", "https://x.example.com/api", "/a{b}", "/a#b"} {
		if _, err := CleanPath(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	// Unset behind a proxy: random, since "/" may belong to another site there.
	if in := frontInbound(t, TunnelTLS, ""); len(in.Path) < 10 {
		t.Errorf("path = %q", in.Path)
	}
}

func TestCheckFrontRefuses(t *testing.T) {
	for name, in := range map[string]Inbound{
		"reality":  {Protocol: "vless", Network: "xhttp", Security: "reality", FrontHost: "x.example.com"},
		"tcp":      {Protocol: "vless", Network: "tcp", FrontHost: "x.example.com"},
		"socks":    {Protocol: "socks", Network: "tcp", FrontHost: "x.example.com"},
		"url":      {Protocol: "vless", Network: "xhttp", FrontHost: "https://x.example.com"},
		"bad addr": {Protocol: "vless", Network: "xhttp", FrontHost: "x.example.com", FrontAddr: "1.2.3.4:443"},
	} {
		if CheckFront(&in) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for s, want := range map[string]int{"203.0.113.10": 0, "203.0.113.10:8443": 8443, "2001:db8::1": 0, "[2001:db8::1]:443": 443} {
		if _, port, err := SplitFrontAddr(s); err != nil || port != want {
			t.Errorf("SplitFrontAddr(%q) = %d, %v", s, port, err)
		}
	}
}

func TestTunnelCodeCarriesFront(t *testing.T) {
	code, link, err := NewTunnelFromExternal(TunnelSpec{Name: "tun", Template: TunnelProxy, Path: "/api",
		FrontHost: "x.example.com", FrontAddr: "203.0.113.10", FrontPort: 8443})
	if err != nil {
		t.Fatal(err)
	}
	in, err := InboundFromTunnelCode(code)
	if err != nil {
		t.Fatal(err)
	}
	if got := ShareLink(*in, ""); got != link || !strings.Contains(link, "@203.0.113.10:8443?") || in.Listen != "127.0.0.1" {
		t.Errorf("rebuilt inbound gives\n%s\nwant\n%s", got, link)
	}
	if _, _, err := NewTunnelFromExternal(TunnelSpec{Name: "tun", Template: TunnelProxy}); err == nil {
		t.Error("accepted without a domain")
	}
}
