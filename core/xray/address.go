package xray

import (
	"encoding/json"
	"fmt"
	"strings"
)

// OutboundIface returns the network interface an outbound is bound to, "" when
// it leaves by the default route.
func OutboundIface(outboundJSON string) string {
	var ob map[string]any
	if json.Unmarshal([]byte(outboundJSON), &ob) != nil {
		return ""
	}
	return str(obj(obj(ob["streamSettings"])["sockopt"])["interface"])
}

// outboundServer returns the object holding an outbound's address/port, nil
// for protocols without one.
func outboundServer(ob map[string]any) map[string]any {
	settings := obj(ob["settings"])
	if settings == nil {
		return nil
	}
	switch strings.ToLower(str(ob["protocol"])) {
	case "vless", "vmess":
		srv, _ := serverAndUser(settings, "vnext")
		return srv
	case "trojan", "shadowsocks":
		srv, _ := serverAndUser(settings, "servers")
		return srv
	}
	return nil
}

// WithEdgeAddress points a CDN-fronted outbound at another edge address of the
// same CDN. The CDN tells sites apart by TLS SNI and HTTP Host, which xray
// takes from the address when they're unset, so both are first pinned to what
// they were. Outbounds that don't go through an HTTP CDN are refused: another
// address would be another server.
func WithEdgeAddress(outboundJSON, addr string) (string, error) {
	if addr = strings.TrimSpace(addr); addr == "" {
		return "", fmt.Errorf("no address given")
	}
	var ob map[string]any
	if err := json.Unmarshal([]byte(outboundJSON), &ob); err != nil {
		return "", fmt.Errorf("outbound JSON: %w", err)
	}
	srv := outboundServer(ob)
	if srv == nil {
		return "", fmt.Errorf("a %s outbound can't be fronted by a CDN", str(ob["protocol"]))
	}
	old, _, err := linkEndpoint(srv)
	if err != nil {
		return "", err
	}
	stream := obj(ob["streamSettings"])
	security := strings.ToLower(str(stream["security"]))
	if security == "reality" {
		return "", fmt.Errorf("a REALITY outbound can't be fronted by a CDN")
	}

	network := normNetwork(str(stream["network"]))
	switch network {
	case "ws", "httpupgrade", "xhttp":
	case "grpc":
		if security != "tls" {
			return "", fmt.Errorf("gRPC through a CDN needs TLS")
		}
	default:
		return "", fmt.Errorf("a %s transport can't be fronted by a CDN (want ws, httpupgrade, xhttp or grpc)", network)
	}
	if err := pinNames(stream, old, security, httpSettingsKey(stream, network)); err != nil {
		return "", err
	}

	srv["address"] = addr
	b, err := json.Marshal(ob)
	return string(b), err
}

func headerHost(h map[string]any) string {
	for k, v := range h {
		if strings.EqualFold(k, "host") {
			return str(v)
		}
	}
	return ""
}
