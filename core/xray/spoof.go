package xray

import (
	"encoding/json"
	"fmt"
	"net"
	"regexp"
	"strings"

	"github.com/ehsan200/em-xray/internal/spoof"
)

var sniRe = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z][a-z0-9-]{0,61}[a-z0-9]$`)

// CanonicalSpoof normalizes an entry's fake SNI, "[method:]domain" as in
// spoof.Parse; "none" means "".
func CanonicalSpoof(name string) (string, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" || name == "none" {
		return "", nil
	}
	_, sni, err := spoof.Parse(name)
	if err != nil {
		return "", err
	}
	if len(sni) > 253 || !sniRe.MatchString(sni) {
		return "", fmt.Errorf("bad fake SNI %q (want a domain name, or none)", sni)
	}
	return name, nil
}

// CheckSpoof reports why a fake SNI can't be shown for an outbound.
func CheckSpoof(outboundJSON string) error {
	_, err := ViaRelay(outboundJSON, 1)
	return err
}

// ViaRelay points an outbound at a relay on a loopback port that leads to its
// server. The names it sends stay what they were, and its interface and source
// address are dropped: they are for the relay to use.
func ViaRelay(outboundJSON string, port int) (string, error) {
	var ob map[string]any
	if err := json.Unmarshal([]byte(outboundJSON), &ob); err != nil {
		return "", fmt.Errorf("outbound JSON: %w", err)
	}
	srv := outboundServer(ob)
	if srv == nil {
		return "", fmt.Errorf("a fake SNI doesn't work with a %s outbound", str(ob["protocol"]))
	}
	old, _, err := linkEndpoint(srv)
	if err != nil {
		return "", err
	}
	stream := obj(ob["streamSettings"])
	network, security := normNetwork(str(stream["network"])), strings.ToLower(str(stream["security"]))
	switch network {
	case "tcp", "ws", "grpc", "httpupgrade", "xhttp":
	default:
		return "", fmt.Errorf("a fake SNI doesn't work with the %s transport", network)
	}
	switch security {
	case "tls":
		for _, p := range anyList(obj(stream["tlsSettings"])["alpn"]) {
			if network == "xhttp" && p == "h3" {
				return "", fmt.Errorf("a fake SNI doesn't work over HTTP/3")
			}
		}
	case "reality":
		if str(obj(stream["realitySettings"])["serverName"]) == "" {
			return "", fmt.Errorf("the outbound has no REALITY serverName")
		}
	default:
		return "", fmt.Errorf("the outbound has no TLS, so there is no SNI to hide")
	}
	key := httpSettingsKey(stream, network)
	set := obj(stream[key])
	if set["downloadSettings"] != nil || obj(set["extra"])["downloadSettings"] != nil {
		return "", fmt.Errorf("a fake SNI doesn't work with a separate xhttp download connection")
	}
	if err := pinNames(stream, old, security, key); err != nil {
		return "", err
	}
	srv["address"], srv["port"] = net.IPv4(127, 0, 0, 1).String(), port
	delete(obj(stream["sockopt"]), "interface")
	delete(ob, "sendThrough")
	b, err := json.Marshal(ob)
	return string(b), err
}

func anyList(v any) []string {
	var out []string
	l, _ := v.([]any)
	for _, x := range l {
		out = append(out, str(x))
	}
	return out
}

// httpSettingsKey is where a transport keeps its HTTP Host, "" for those
// without one.
func httpSettingsKey(stream map[string]any, network string) string {
	switch network {
	case "ws":
		return "wsSettings"
	case "httpupgrade":
		return "httpupgradeSettings"
	case "xhttp":
		if _, ok := stream["xhttpSettings"]; !ok && stream["splithttpSettings"] != nil {
			return "splithttpSettings"
		}
		return "xhttpSettings"
	}
	return ""
}

// pinNames writes down the TLS SNI and HTTP Host that xray otherwise takes
// from the server address, old, so that the address can change.
func pinNames(stream map[string]any, old, security, key string) error {
	name := old
	switch security {
	case "tls":
		tls := obj(stream["tlsSettings"])
		if tls == nil {
			tls = map[string]any{}
			stream["tlsSettings"] = tls
		}
		if sni := str(tls["serverName"]); sni != "" {
			name = sni
		} else {
			if net.ParseIP(old) != nil {
				return fmt.Errorf("the outbound has no TLS serverName; set it to the site's domain first")
			}
			tls["serverName"] = old
		}
	case "reality":
		name = str(obj(stream["realitySettings"])["serverName"])
	}
	if key == "" {
		return nil
	}
	set := obj(stream[key])
	if set == nil {
		set = map[string]any{}
		stream[key] = set
	}
	if str(set["host"]) == "" && headerHost(obj(set["headers"])) == "" {
		if net.ParseIP(name) != nil {
			return fmt.Errorf("the outbound has no Host; set it to the site's domain first")
		}
		set["host"] = name
	}
	return nil
}
