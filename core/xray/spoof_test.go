package xray

import (
	"strings"
	"testing"
)

func TestViaRelay(t *testing.T) {
	const base = `{"protocol":"vless","sendThrough":"10.0.0.2","settings":{"vnext":[{"address":"site.example.com","port":443,"users":[{"id":"u"}]}]},"streamSettings":`
	got, err := ViaRelay(base+`{"network":"ws","security":"tls","sockopt":{"interface":"ppp0","mark":3}}}`, 4321)
	if err != nil {
		t.Fatal(err)
	}
	if h, p, _ := OutboundEndpoint(got); h != "127.0.0.1" || p != 4321 {
		t.Errorf("dials %s:%d", h, p)
	}
	for _, want := range []string{`"serverName":"site.example.com"`, `"host":"site.example.com"`, `"mark":3`} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %s: %s", want, got)
		}
	}
	// Bound to another interface it couldn't reach the relay on loopback.
	if strings.Contains(got, "ppp0") || strings.Contains(got, "sendThrough") {
		t.Errorf("still bound: %s", got)
	}
	for name, stream := range map[string]string{
		"reality":  `{"network":"tcp","security":"reality","realitySettings":{"serverName":"a.example.com"}}`,
		"tcp tls":  `{"network":"raw","security":"tls"}`,
		"grpc tls": `{"network":"grpc","security":"tls"}`,
	} {
		if err := CheckSpoof(base + stream + "}"); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, stream := range map[string]string{
		"no tls":   `{"network":"ws"}`,
		"kcp":      `{"network":"kcp","security":"tls"}`,
		"h3":       `{"network":"xhttp","security":"tls","tlsSettings":{"alpn":["h3"]}}`,
		"download": `{"network":"xhttp","security":"tls","xhttpSettings":{"extra":{"downloadSettings":{"address":"b.example.com"}}}}`,
	} {
		if CheckSpoof(base+stream+"}") == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if CheckSpoof(`{"protocol":"wireguard","settings":{}}`) == nil {
		t.Error("wireguard accepted")
	}
}

func TestCanonicalSpoof(t *testing.T) {
	for in, want := range map[string]string{" WWW.Example.com ": "www.example.com", "none": "", "seq:a.com": "seq:a.com", "ttl9:a.com": "ttl9:a.com", "foo:a.com": "!", "": "", "1.2.3.4": "!", "host": "!", "a b.com": "!", "x.com:443": "!"} {
		got, err := CanonicalSpoof(in)
		if err != nil {
			got = "!"
		}
		if got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}
