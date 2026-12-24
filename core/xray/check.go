package xray

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
)

// CheckExit is a WireGuard exit (WARP) the daemon tests through the running
// xray. It can't be tested from a throwaway process like other entries: a
// second session on the same key takes the peer's replies away from the first.
type CheckExit struct {
	Name string // entry name
	Tag  string // its outbound tag
	User string // socks user routed to it on CheckPort
	Pass string
}

// CheckExits lists the enabled WireGuard entries traffic exits through.
func CheckExits(entries []XrayEntry) []CheckExit {
	var out []CheckExit
	for _, e := range entries {
		if !e.Enabled || e.IsMaster() || !IsWireGuard(e.Outbound) {
			continue
		}
		h := sha256.Sum256([]byte("emx-check:" + e.Name + ":" + e.Outbound))
		key := sanitizeKey(e.Name)
		out = append(out, CheckExit{Name: e.Name, Tag: "out-" + key, User: "check-" + key, Pass: fmt.Sprintf("%x", h[:16])})
	}
	return out
}

// IsWireGuard reports whether an outbound is WireGuard (WARP included).
func IsWireGuard(outbound string) bool {
	var ob struct {
		Protocol string `json:"protocol"`
	}
	return json.Unmarshal([]byte(outbound), &ob) == nil && strings.EqualFold(ob.Protocol, "wireguard")
}

// checkInbound is the loopback inbound and routing rules that let the daemon
// leave through each CheckExit by user name; nil without any.
func checkInbound(entries []XrayEntry) (map[string]any, []any) {
	exits := CheckExits(entries)
	if len(exits) == 0 {
		return nil, nil
	}
	var accounts, rules []any
	for _, x := range exits {
		accounts = append(accounts, map[string]any{"user": x.User, "pass": x.Pass})
		rules = append(rules, map[string]any{
			"type": "field", "inboundTag": []any{CheckTag}, "user": []any{x.User}, "outboundTag": x.Tag,
		})
	}
	return map[string]any{
		"tag": CheckTag, "listen": "127.0.0.1", "port": CheckPort, "protocol": "socks",
		"settings": map[string]any{"auth": "password", "accounts": accounts, "udp": false},
	}, rules
}
