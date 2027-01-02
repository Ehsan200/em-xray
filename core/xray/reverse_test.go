package xray

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

type revConfig struct {
	Inbounds []struct {
		Tag      string
		Settings struct {
			Clients []struct {
				ID      string
				Reverse *struct{ Tag string }
			}
		}
	}
	Outbounds []struct {
		Tag      string
		Settings map[string]any
	}
	Routing struct {
		DomainStrategy string
		Rules          []struct {
			InboundTag  []string
			IP          []string
			OutboundTag string
		}
	}
}

func generateRev(t *testing.T, es []XrayEntry, ins []Inbound) revConfig {
	t.Helper()
	raw, err := Generate(es, ins, nil, GenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var c revConfig
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestGenerateInternalEnd(t *testing.T) {
	tun := Inbound{Name: "tun", Enabled: true, Protocol: "vless", Network: "xhttp", UUID: "u1", Port: 443, Target: TargetTunnel,
		Users: []InboundUser{{UUID: "extra", Email: "x"}}}
	users := Inbound{Name: "users", Enabled: true, Protocol: "socks", Port: 1080, Target: "reverse:tun"}
	c := generateRev(t, nil, []Inbound{tun, users})
	for _, in := range c.Inbounds {
		if in.Tag != "in-tun" {
			continue
		}
		if cl := in.Settings.Clients; len(cl) != 1 || cl[0].Reverse == nil || cl[0].Reverse.Tag != "rev-tun" {
			t.Fatalf("tunnel clients = %+v, want one with reverse tag rev-tun", cl)
		}
	}
	var users2 string
	for _, r := range c.Routing.Rules {
		if slices.Contains(r.InboundTag, "in-users") {
			users2 = r.OutboundTag
		}
	}
	if users2 != "rev-tun" {
		t.Fatalf("users leave by %q, want rev-tun", users2)
	}
	if c.Routing.DomainStrategy != "" {
		t.Fatalf("domainStrategy = %q on the internal server", c.Routing.DomainStrategy)
	}
	// A disabled tunnel must not break the users' inbound; a missing one is an error.
	tun.Enabled = false
	generateRev(t, nil, []Inbound{tun, users})
	if _, err := Generate(nil, []Inbound{users}, nil, GenOptions{}); err == nil {
		t.Fatal("a target naming no tunnel was accepted")
	}
}

func TestGenerateExternalEnd(t *testing.T) {
	pl, err := ParseLink("vless://11111111-1111-1111-1111-111111111111@x.example.com:443?type=xhttp&security=tls&path=%2Fapi&sni=x.example.com#t")
	if err != nil {
		t.Fatal(err)
	}
	e := XrayEntry{Name: "tun", Enabled: true, Mux: true, Outbound: string(pl.Outbound), Reverse: TargetDirect}
	c := generateRev(t, []XrayEntry{e}, nil)
	i := slices.IndexFunc(c.Outbounds, func(o struct {
		Tag      string
		Settings map[string]any
	}) bool {
		return o.Tag == "out-tun"
	})
	set := c.Outbounds[i].Settings
	if set["vnext"] != nil || set["address"] != "x.example.com" || str(set["port"]) != "443" || obj(set["reverse"])["tag"] != "revin-tun" {
		t.Fatalf("settings = %v, want the short form with reverse", set)
	}
	var rules []string
	for _, r := range c.Routing.Rules {
		if slices.Contains(r.InboundTag, "revin-tun") {
			rules = append(rules, r.OutboundTag)
			if r.OutboundTag == "block" && !slices.Contains(r.IP, "127.0.0.0/8") {
				t.Fatalf("guard = %v", r.IP)
			}
		}
	}
	if !slices.Equal(rules, []string{"block", "direct"}) || c.Routing.DomainStrategy != "IPOnDemand" {
		t.Fatalf("rules = %v, strategy %q; want the private-address guard before direct", rules, c.Routing.DomainStrategy)
	}
}

// An outbound copied from a hand-written config of a newer xray.
func TestNormalizeReverseOutbound(t *testing.T) {
	in := `{"tag":"reverse-connection","protocol":"vless","settings":{"address":"203.0.113.5","port":443,"id":"u","encryption":"none","reverse":{"tag":"reverse-bridge"}},
	"streamSettings":{"method":"xhttp","xhttpSettings":{"path":"/api"},"security":"tls","tlsSettings":{"serverName":"x.example.com","alpn":["h2"]}}}`
	out, rev := NormalizeReverseOutbound(in)
	if !rev || strings.Contains(out, `"method"`) || !strings.Contains(out, `"network":"xhttp"`) || !strings.Contains(out, `"vnext"`) {
		t.Fatalf("reverse=%v\n%s", rev, out)
	}
	if err := CheckReverseOutbound(out); err != nil {
		t.Fatal(err)
	}
	if _, err := OutboundLink(out, "x"); err != nil {
		t.Fatalf("no link: %v", err)
	}
	plain := `{"protocol":"vless","settings":{"vnext":[]}}`
	if got, rev := NormalizeReverseOutbound(plain); got != plain || rev {
		t.Fatalf("a normal outbound was changed: %s", got)
	}
	for _, bad := range []string{`{"protocol":"trojan"}`, `{"protocol":"vless","settings":{}}`, `{`} {
		if CheckReverseOutbound(bad) == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestTunnelCodeRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		template, host string
		port           int
	}{{TunnelReality, "203.0.113.5", 443}, {TunnelCaddy, "x.example.com", 0}, {TunnelTLS, "203.0.113.5", 8443}} {
		code, link, err := NewTunnelFromExternal(TunnelSpec{Name: "my tunnel", Template: tc.template, Host: tc.host, Port: tc.port})
		if err != nil {
			t.Fatal(err)
		}
		in, err := InboundFromTunnelCode("  " + code + "\n")
		if err != nil {
			t.Fatal(err)
		}
		// The internal server must accept exactly what the external one dials.
		if got := ShareLink(*in, in.PublicHost); got != link || !in.IsTunnel() {
			t.Errorf("%s: rebuilt inbound gives\n%s\nwant\n%s", tc.template, got, link)
		}
		t.Logf("%s: code is %d characters", tc.template, len(code))
		for _, bad := range []string{"", link, code[:len(code)-20], code + "!"} {
			if _, err := InboundFromTunnelCode(bad); err == nil {
				t.Errorf("accepted %.40q", bad)
			}
		}
	}
	if _, _, err := NewTunnelFromExternal(TunnelSpec{Name: "x", Template: "vless-tls-ws", Host: "h", Port: 443}); err == nil {
		t.Error("a template the wizard does not offer was accepted")
	}
}

func TestRenameEntryMovesReverseTarget(t *testing.T) {
	s := memStore(t)
	for _, e := range []*XrayEntry{{Name: "exit", Outbound: "{}", Enabled: true}, {Name: "tun", Outbound: "{}", Enabled: true, Reverse: "xray:exit"}} {
		if err := s.CreateEntry(e); err != nil {
			t.Fatal(err)
		}
	}
	e, _ := s.GetEntryByName("exit")
	if err := s.RenameEntry(e.ID, "warp"); err != nil {
		t.Fatal(err)
	}
	if tun, _ := s.GetEntryByName("tun"); tun.Reverse != "xray:warp" {
		t.Fatalf("reverse = %q", tun.Reverse)
	}
}
