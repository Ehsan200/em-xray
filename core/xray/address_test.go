package xray

import (
	"encoding/json"
	"testing"
)

func TestWithEdgeAddressKeepsIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, link    string
		key           string // transport settings object
		sni, host     string
		viaHeaderHost bool
	}{
		{"explicit sni and host", "vless://u@old.example.com:2087?type=ws&security=tls&sni=a.example.com&host=b.example.com", "wsSettings", "a.example.com", "b.example.com", true},
		{"both implied by the address", "vless://u@old.example.com:2087?type=ws&security=tls", "wsSettings", "old.example.com", "old.example.com", false},
		{"xhttp host implied by sni", "trojan://p@104.16.0.1:2087?type=xhttp&security=tls&sni=a.example.com", "xhttpSettings", "a.example.com", "a.example.com", false},
		{"plain httpupgrade", "vless://u@old.example.com:8080?type=httpupgrade", "httpupgradeSettings", "", "old.example.com", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pl, err := ParseLink(tc.link)
			if err != nil {
				t.Fatal(err)
			}
			got, err := WithEdgeAddress(string(pl.Outbound), "172.64.1.2")
			if err != nil {
				t.Fatal(err)
			}
			if h, p, ok := OutboundEndpoint(got); !ok || h != "172.64.1.2" || (p != 2087 && p != 8080) {
				t.Errorf("endpoint %s:%d", h, p)
			}
			var ob map[string]any
			if err := json.Unmarshal([]byte(got), &ob); err != nil {
				t.Fatal(err)
			}
			stream := obj(ob["streamSettings"])
			if sni := str(obj(stream["tlsSettings"])["serverName"]); sni != tc.sni {
				t.Errorf("sni %q, want %q", sni, tc.sni)
			}
			set := obj(stream[tc.key])
			host := str(set["host"])
			if tc.viaHeaderHost {
				host = headerHost(obj(set["headers"]))
			}
			if host != tc.host {
				t.Errorf("host %q, want %q", host, tc.host)
			}
		})
	}
}

func TestWithEdgeAddressRefusesNonCDN(t *testing.T) {
	for name, ob := range map[string]string{
		"reality":   `{"protocol":"vless","settings":{"vnext":[{"address":"a.b","port":443}]},"streamSettings":{"network":"xhttp","security":"reality"}}`,
		"raw tcp":   `{"protocol":"vless","settings":{"vnext":[{"address":"a.b","port":443}]},"streamSettings":{"network":"tcp","security":"tls"}}`,
		"no stream": `{"protocol":"vless","settings":{"vnext":[{"address":"a.b","port":443}]}}`,
		"wireguard": `{"protocol":"wireguard","settings":{"peers":[{"endpoint":"1.2.3.4:5"}]}}`,
		"no sni":    `{"protocol":"vless","settings":{"vnext":[{"address":"1.2.3.4","port":443}]},"streamSettings":{"network":"ws","security":"tls"}}`,
		"no host":   `{"protocol":"vless","settings":{"vnext":[{"address":"1.2.3.4","port":80}]},"streamSettings":{"network":"ws"}}`,
		"grpc h2c":  `{"protocol":"vless","settings":{"vnext":[{"address":"a.b","port":80}]},"streamSettings":{"network":"grpc"}}`,
	} {
		if got, err := WithEdgeAddress(ob, "104.16.0.1"); err == nil {
			t.Errorf("%s accepted: %s", name, got)
		}
	}
}
