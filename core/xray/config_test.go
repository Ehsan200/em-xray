package xray

import (
	"bytes"
	"encoding/json"
	"testing"
)

func genMap(t *testing.T, entries []XrayEntry, inbounds []Inbound) map[string]any {
	t.Helper()
	b, err := Generate(entries, inbounds, nil, GenOptions{AccessLog: "/a", ErrorLog: "/e"})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return m
}

func TestGenerateEntriesAndInbounds(t *testing.T) {
	entries := []XrayEntry{
		{Name: "beta", Enabled: true, Outbound: `{"protocol":"vless","settings":{}}`},
		{Name: "alpha", Enabled: true, Outbound: `{"protocol":"trojan","settings":{}}`},
		{Name: "off", Enabled: false, Outbound: `{"protocol":"vless","settings":{}}`},
	}
	inbounds := []Inbound{
		{Name: "sock", Enabled: true, Protocol: "socks", Port: 11800, Target: "xray:alpha"},
	}
	m := genMap(t, entries, inbounds)

	// in-sock plus emx's own: the api dokodemo and the check inbound.
	ins := m["inbounds"].([]any)
	if len(ins) != 3 {
		t.Fatalf("inbounds = %d, want 3 (in-sock + api + check)", len(ins))
	}
	if tag := dig(t, ins, 0, "tag"); tag != "in-sock" {
		t.Errorf("inbound tag = %v", tag)
	}
	if tag := dig(t, ins, 1, "tag"); tag != ApiTag {
		t.Errorf("second inbound should be api, got %v", tag)
	}

	outs := m["outbounds"].([]any)
	// block, direct, out-alpha, out-beta (disabled 'off' excluded)
	if len(outs) != 4 {
		t.Fatalf("outbounds = %d, want 4", len(outs))
	}
	// block MUST be first: xray takes outbounds[0] as its default handler, so a
	// routing miss has to blackhole rather than egress from this box's IP.
	if dig(t, outs, 0, "tag") != "block" || dig(t, outs, 1, "tag") != "direct" {
		t.Errorf("block must lead outbounds, then direct; got %v/%v",
			dig(t, outs, 0, "tag"), dig(t, outs, 1, "tag"))
	}

	// api rule is prepended first; the user rule follows, then one check rule
	// per enabled entry.
	rules := dig(t, m, "routing", "rules").([]any)
	if len(rules) != 4 {
		t.Fatalf("rules = %d, want 4 (api + in-sock + check alpha, beta)", len(rules))
	}
	if dig(t, ins, 2, "listen") != "127.0.0.1" || dig(t, ins, 2, "settings", "auth") != "password" {
		t.Errorf("the check inbound must be loopback-only with a login, got %v", ins[2])
	}
	if dig(t, rules, 0, "outboundTag") != ApiTag {
		t.Errorf("api rule must be first, got %v", rules)
	}
	if dig(t, rules, 1, "outboundTag") != "out-alpha" {
		t.Errorf("rule should route in-sock → out-alpha, got %v", rules)
	}

	// stats + traffic policy must always be present.
	if _, ok := m["stats"]; !ok {
		t.Error("stats must be enabled")
	}
	if dig(t, m, "policy", "system", "statsInboundUplink") != true {
		t.Error("inbound traffic stats policy must be on")
	}
	// Explicit connection policy next to the per-user counters.
	for k, want := range map[string]float64{"handshake": 8, "connIdle": 1800, "uplinkOnly": 2, "downlinkOnly": 5} {
		if got := dig(t, m, "policy", "levels", "0", k); got != want {
			t.Errorf("policy.levels.0.%s = %v, want %v", k, got, want)
		}
	}
	if dig(t, m, "policy", "levels", "0", "statsUserUplink") != true {
		t.Error("per-user counters must stay on")
	}
}

func TestBuildInboundSocksAuth(t *testing.T) {
	inbounds := []Inbound{
		{Name: "pub", Enabled: true, Protocol: "socks", Listen: "0.0.0.0", Port: 11800,
			SocksUser: "alice", Password: "secret", Target: "direct"},
	}
	m := genMap(t, nil, inbounds)
	ins := m["inbounds"].([]any)
	if dig(t, ins, 0, "settings", "auth") != "password" {
		t.Fatalf("public socks should use password auth, got %v", dig(t, ins, 0, "settings", "auth"))
	}
	accts := dig(t, ins, 0, "settings", "accounts").([]any)
	if len(accts) != 1 || dig(t, accts, 0, "user") != "alice" || dig(t, accts, 0, "pass") != "secret" {
		t.Fatalf("socks accounts wrong: %v", accts)
	}
}

func TestBuildInboundSocksNoAuth(t *testing.T) {
	inbounds := []Inbound{
		{Name: "loc", Enabled: true, Protocol: "socks", Port: 11800, Target: "direct"},
	}
	m := genMap(t, nil, inbounds)
	ins := m["inbounds"].([]any)
	if dig(t, ins, 0, "settings", "auth") != "noauth" {
		t.Fatalf("no-cred socks should be noauth, got %v", dig(t, ins, 0, "settings", "auth"))
	}
	if _, ok := dig(t, ins, 0, "settings").(map[string]any)["accounts"]; ok {
		t.Fatal("noauth socks must not have accounts")
	}
}

func TestBuildCaddyXHTTPInbound(t *testing.T) {
	in, err := NewInboundFromTemplate("edge", "vless-caddy-xhttp", "direct")
	if err != nil {
		t.Fatal(err)
	}
	in.PublicHost = "x.example.com"
	m := genMap(t, nil, []Inbound{*in})
	ib := m["inbounds"].([]any)[0].(map[string]any)
	if _, ok := ib["port"]; ok {
		t.Fatal("Unix-socket inbound must not emit a TCP port")
	}
	if ib["listen"] != in.Listen {
		t.Fatalf("listen = %v, want %q", ib["listen"], in.Listen)
	}
	if got := dig(t, ib, "settings", "clients", 0, "email"); got != in.ClientEmail {
		t.Fatalf("email = %v, want %q", got, in.ClientEmail)
	}
	if got := dig(t, ib, "streamSettings", "xhttpSettings", "mode"); got != "packet-up" {
		t.Fatalf("mode = %v", got)
	}
}

func TestGenerateRejectsMissingTarget(t *testing.T) {
	inbounds := []Inbound{{Name: "x", Enabled: true, Protocol: "socks", Port: 11800, Target: "xray:ghost"}}
	if _, err := Generate(nil, inbounds, nil, GenOptions{}); err == nil {
		t.Error("inbound targeting a nonexistent entry should error")
	}
}

func TestGenerateDeterministic(t *testing.T) {
	a := []XrayEntry{
		{Name: "a", Enabled: true, Outbound: `{"protocol":"vless","settings":{}}`},
		{Name: "b", Enabled: true, Outbound: `{"protocol":"vless","settings":{}}`},
	}
	b := []XrayEntry{a[1], a[0]} // reversed input order
	g1, _ := Generate(a, nil, nil, GenOptions{})
	g2, _ := Generate(b, nil, nil, GenOptions{})
	if !bytes.Equal(g1, g2) {
		t.Error("generate must be order-independent (deterministic)")
	}
}

func TestHealXHTTPExtra(t *testing.T) {
	// extra stored as a JSON *string* → healed to an object.
	ob, err := entryOutbound(`{"protocol":"vless","streamSettings":{"network":"xhttp","xhttpSettings":{"extra":"{\"scMaxEachPostBytes\":1000000}"}}}`, "out-x")
	if err != nil {
		t.Fatal(err)
	}
	extra := dig(t, ob, "streamSettings", "xhttpSettings", "extra")
	if _, ok := extra.(map[string]any); !ok {
		t.Errorf("extra should be healed to object, got %T", extra)
	}

	// unparseable string → dropped so xray still starts.
	ob2, _ := entryOutbound(`{"protocol":"vless","streamSettings":{"network":"xhttp","xhttpSettings":{"extra":"not json"}}}`, "out-y")
	xs := dig(t, ob2, "streamSettings", "xhttpSettings").(map[string]any)
	if _, present := xs["extra"]; present {
		t.Error("unparseable extra should be dropped")
	}
}

func TestAssignInboundPorts(t *testing.T) {
	inbounds := []Inbound{
		{Name: "keep", Enabled: true, Port: 11805}, // pre-assigned, retained
		{Name: "new1", Enabled: true},
		{Name: "off", Enabled: false}, // disabled: no port
		{Name: "new2", Enabled: true},
		{Name: "unix", Enabled: true, Listen: "/tmp/emx.sock,0666"},
	}
	changed := AssignInboundPorts(inbounds)
	if len(changed) != 2 {
		t.Fatalf("changed = %d, want 2", len(changed))
	}
	if inbounds[0].Port != 11805 {
		t.Error("pre-assigned port must be retained")
	}
	if inbounds[1].Port != 11800 || inbounds[3].Port != 11801 {
		t.Errorf("new ports = %d,%d; want lowest-free 11800,11801", inbounds[1].Port, inbounds[3].Port)
	}
	if inbounds[2].Port != 0 {
		t.Error("disabled inbound must not get a port")
	}
	if inbounds[4].Port != 0 {
		t.Error("Unix-socket inbound must not get a TCP port")
	}
}

// TestGenerateProbeInterval checks the observatory cadence is configurable and
// falls back to the default. The interval doubles as the fail-closed window
// after a restart, so it has to be reachable from settings.
func TestGenerateProbeInterval(t *testing.T) {
	entries := []XrayEntry{{Name: "m", Enabled: true, Dialer: "xray:n", Outbound: `{"protocol":"freedom"}`}}
	inbounds := []Inbound{{Name: "g", Enabled: true, Protocol: "socks", Port: 12001, Target: "master:m"}}
	slots := []Slot{{Master: "m", Members: []SlotMember{{Key: "n", Outbound: `{"protocol":"freedom"}`}}}}

	read := func(t *testing.T, opts GenOptions) string {
		t.Helper()
		b, err := Generate(entries, inbounds, slots, opts)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		obs, ok := m["burstObservatory"].(map[string]any)
		if !ok {
			t.Fatal("no burstObservatory in config")
		}
		ping := obs["pingConfig"].(map[string]any)
		if ping["sampling"] != float64(DefaultProbeSampling) || ping["timeout"] != DefaultPingTimeout {
			t.Errorf("pingConfig = %v, want sampling %d timeout %s", ping, DefaultProbeSampling, DefaultPingTimeout)
		}
		return ping["interval"].(string)
	}

	if got := read(t, GenOptions{}); got != DefaultProbeInterval {
		t.Errorf("default probeInterval = %q, want %q", got, DefaultProbeInterval)
	}
	if got := read(t, GenOptions{ProbeInterval: "10s"}); got != "10s" {
		t.Errorf("probeInterval = %q, want 10s", got)
	}
}
