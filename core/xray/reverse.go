package xray

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
)

// VLESS reverse tunnels.
//
// Two servers, three roles:
//
//	users → INTERNAL server ⇐ tunnel ⇐ EXTERNAL server → internet
//
// The external server gives the final internet. It dials the internal one and
// keeps that connection open, so the internal server needs no way out of its
// own; users connect to the internal server and their traffic goes back along
// the tunnel.
//
//   - Internal: a vless inbound with target "tunnel" is where the external
//     server connects. Its client carries `reverse`, and xray creates an
//     outbound with ReverseTag while the external server is connected. Other
//     inbounds use it with target "reverse:NAME". With no tunnel connected that
//     tag doesn't exist, and xray closes the connection: nothing leaves by the
//     internal server's own address.
//   - External: an entry with Reverse set dials the internal server. What comes
//     back arrives as an inbound tagged ReverseInTag and leaves by the target
//     in Reverse.

// ReverseTag is the internal server's outbound into tunnel inbound name.
func ReverseTag(name string) string { return "rev-" + sanitizeKey(name) }

// ReverseInTag is the external server's inbound tag for traffic that arrives
// through entry name.
func ReverseInTag(name string) string { return "revin-" + sanitizeKey(name) }

// IsTunnel reports whether the inbound is where an external server connects.
func (in Inbound) IsTunnel() bool { return strings.TrimSpace(in.Target) == TargetTunnel }

// IsReverse reports whether the entry is the external end of a reverse tunnel.
func (e XrayEntry) IsReverse() bool { return strings.TrimSpace(e.Reverse) != "" }

// privateNets are the addresses a tunnel's users can't reach on the external
// server when its exit is "direct": that server itself and its local networks.
var privateNets = []any{
	"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16",
	"172.16.0.0/12", "192.168.0.0/16", "::/127", "fc00::/7", "fe80::/10",
}

// CheckReverseOutbound reports why an outbound can't be the external end of a
// reverse tunnel, nil when it can.
func CheckReverseOutbound(outbound string) error {
	var ob map[string]any
	if err := json.Unmarshal([]byte(outbound), &ob); err != nil {
		return fmt.Errorf("bad outbound json: %w", err)
	}
	return setReverse(ob, "check")
}

// setReverse makes a vless outbound the external end of a tunnel whose traffic
// arrives with the given inbound tag. xray accepts `reverse` only in the
// short settings form (address/port/id), not under vnext.
func setReverse(ob map[string]any, tag string) error {
	if p := str(ob["protocol"]); p != "vless" {
		return fmt.Errorf("a reverse tunnel needs a vless link, not %q", p)
	}
	settings := obj(ob["settings"])
	srv, user := serverAndUser(settings, "vnext")
	if srv != nil {
		settings = map[string]any{"address": srv["address"], "port": srv["port"]}
		for k, v := range user {
			settings[k] = v
		}
	}
	if str(settings["address"]) == "" || str(settings["id"]) == "" {
		return fmt.Errorf("a reverse tunnel needs the internal server's address and id")
	}
	if str(settings["encryption"]) == "" {
		settings["encryption"] = "none"
	}
	settings["reverse"] = map[string]any{"tag": tag}
	ob["settings"] = settings
	return nil
}

// NormalizeReverseOutbound turns a pasted outbound into the form entries are
// stored in, and reports whether it was the external end of a reverse tunnel.
// Newer xray versions call streamSettings.network "method"; the embedded one
// ignores that name and would silently speak plain tcp, so it is renamed.
func NormalizeReverseOutbound(outbound string) (string, bool) {
	var ob map[string]any
	if json.Unmarshal([]byte(outbound), &ob) != nil {
		return outbound, false
	}
	changed := false
	if ss, ok := ob["streamSettings"].(map[string]any); ok {
		if m, ok := ss["method"]; ok {
			if _, has := ss["network"]; !has {
				ss["network"] = m
			}
			delete(ss, "method")
			changed = true
		}
	}
	reverse := false
	if settings, ok := ob["settings"].(map[string]any); ok && str(ob["protocol"]) == "vless" {
		if _, ok := settings["reverse"]; ok {
			reverse, changed = true, true
			user := map[string]any{}
			for k, v := range settings {
				switch k {
				case "address", "port", "reverse":
				default:
					user[k] = v
				}
			}
			ob["settings"] = map[string]any{"vnext": []any{map[string]any{
				"address": settings["address"], "port": settings["port"], "users": []any{user},
			}}}
		}
	}
	if !changed {
		return outbound, false
	}
	b, err := json.Marshal(ob)
	if err != nil {
		return outbound, false
	}
	return string(b), reverse
}

// CheckTunnelInbound reports why an inbound can't accept a reverse tunnel.
func CheckTunnelInbound(in Inbound) error {
	if in.Protocol != "vless" {
		return fmt.Errorf("a reverse tunnel needs a vless inbound (for example template vless-reality-xhttp), not %s", in.Protocol)
	}
	return nil
}

// TunnelCheck is the login on CheckPort that leaves through a tunnel inbound.
func TunnelCheck(in Inbound) CheckExit {
	c := checkExit(XrayEntry{Name: in.Name, Outbound: in.UUID})
	c.Tag, c.User = ReverseTag(in.Name), "check-"+ReverseTag(in.Name)
	return c
}

// TunnelCode carries a tunnel set up on the external server over to the
// internal one: everything its tunnel inbound needs, so nothing has to travel
// back. It holds the inbound's credentials, so it is as secret as a key.
type TunnelCode struct {
	Name     string `json:"n"`
	Template string `json:"t"`
	Host     string `json:"h"`
	Port     int    `json:"p,omitempty"`
	UUID     string `json:"u"`
	Path     string `json:"w,omitempty"`
	Private  string `json:"k,omitempty"`
	Public   string `json:"b,omitempty"`
	ShortID  string `json:"s,omitempty"`
	SNI      string `json:"i,omitempty"`
	Dest     string `json:"d,omitempty"`
	Cert     string `json:"c,omitempty"`
	Key      string `json:"y,omitempty"`

	FrontHost string `json:"fh,omitempty"`
	FrontAddr string `json:"fa,omitempty"`
	FrontPort int    `json:"fp,omitempty"`
}

const tunnelCodePrefix = "emx-tunnel-"

// The templates a tunnel can be set up with. REALITY needs a real HTTPS site
// the internal server can open at any time; the self-signed one needs nothing.
const (
	TunnelReality = "vless-reality-xhttp"
	TunnelCaddy   = "vless-caddy-xhttp"
	TunnelTLS     = "vless-tls-xhttp"
	TunnelProxy   = "vless-proxy-xhttp"
)

func tunnelTemplate(name string) bool {
	return name == TunnelReality || name == TunnelCaddy || name == TunnelTLS || name == TunnelProxy
}

// TunnelSpec is how a tunnel set up on the external server reaches the internal
// one. Host may stay empty, and Port too for TunnelProxy, when a front is given.
type TunnelSpec struct {
	Name, Template, Host string
	Port                 int
	Path                 string // "" = the template's, random behind a front

	FrontHost, FrontAddr string
	FrontPort            int
}

// NewTunnelFromExternal prepares a tunnel on the external server: the code to
// paste on the internal server, and the link this server dials it with.
func NewTunnelFromExternal(spec TunnelSpec) (code, link string, err error) {
	name, template, host, port := spec.Name, spec.Template, spec.Host, spec.Port
	if !tunnelTemplate(template) {
		return "", "", fmt.Errorf("template %q can't be set up from the external server", template)
	}
	if strings.TrimSpace(host) == "" && spec.FrontHost == "" {
		return "", "", fmt.Errorf("the internal server's address is required")
	}
	in, err := NewInboundFromTemplate(name, template, TargetTunnel)
	if err != nil {
		return "", "", err
	}
	in.PublicHost = host
	in.FrontHost, in.FrontAddr, in.FrontPort = spec.FrontHost, spec.FrontAddr, spec.FrontPort
	if err := SetFrontPath(in, spec.Path); err != nil {
		return "", "", err
	}
	if template == TunnelProxy && !in.HasFront() {
		return "", "", fmt.Errorf("your proxy's domain is required")
	}
	if !IsUnixInbound(*in) && !(port == 0 && template == TunnelProxy) {
		if port < 1 || port > 65535 {
			return "", "", fmt.Errorf("bad port %d", port)
		}
		in.Port = port
	}
	b, err := json.Marshal(TunnelCode{
		Name: in.Name, Template: template, Host: host, Port: in.Port, UUID: in.UUID, Path: in.Path,
		Private: in.RealityPrivateKey, Public: in.RealityPublicKey, ShortID: in.RealityShortID,
		SNI: in.RealitySNI, Dest: in.RealityDest, Cert: in.TLSCert, Key: in.TLSKey,
		FrontHost: in.FrontHost, FrontAddr: in.FrontAddr, FrontPort: in.FrontPort,
	})
	if err != nil {
		return "", "", err
	}
	return tunnelCodePrefix + base64.RawURLEncoding.EncodeToString(b), ShareLink(*in, host), nil
}

// InboundFromTunnelCode rebuilds the tunnel inbound a code describes.
func InboundFromTunnelCode(code string) (*Inbound, error) {
	raw, ok := strings.CutPrefix(strings.TrimSpace(code), tunnelCodePrefix)
	if !ok {
		return nil, fmt.Errorf("not a tunnel setup code (it starts with %s)", tunnelCodePrefix)
	}
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return nil, fmt.Errorf("the setup code is incomplete or damaged: copy it again")
	}
	var c TunnelCode
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("the setup code is incomplete or damaged: copy it again")
	}
	if !tunnelTemplate(c.Template) {
		return nil, fmt.Errorf("the setup code uses an unknown template %q: update emx on this server", c.Template)
	}
	if c.UUID == "" || (c.Template == TunnelReality && (c.Port == 0 || c.Private == "" || c.Public == "")) ||
		(c.Template == TunnelTLS && (c.Port == 0 || c.Cert == "" || c.Key == "")) ||
		(c.Template == TunnelProxy && (c.FrontHost == "" || c.Path == "")) {
		return nil, fmt.Errorf("the setup code is incomplete: copy it again")
	}
	in, err := NewInboundFromTemplate(c.Name, c.Template, TargetTunnel)
	if err != nil {
		return nil, err
	}
	in.PublicHost, in.Port, in.UUID, in.Path = c.Host, c.Port, c.UUID, c.Path
	in.RealityPrivateKey, in.RealityPublicKey, in.RealityShortID = c.Private, c.Public, c.ShortID
	in.RealitySNI, in.RealityDest = c.SNI, c.Dest
	in.TLSCert, in.TLSKey = c.Cert, c.Key
	in.FrontHost, in.FrontAddr, in.FrontPort = c.FrontHost, c.FrontAddr, c.FrontPort
	if err := CheckFront(in); err != nil {
		return nil, err
	}
	return in, nil
}
