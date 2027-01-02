package xray

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
)

// CheckExit is a WireGuard exit (WARP) the daemon tests through the running
// xray. It can't be tested from a throwaway process like other entries: a
// second session on the same key takes the peer's replies away from the first.
type CheckExit struct {
	Name string // entry name
	Tag  string // its outbound tag
	User string // socks user routed to it on CheckPort (see checkInbound)
	Pass string
}

// CheckExits lists the enabled WireGuard entries traffic exits through.
func CheckExits(entries []XrayEntry) []CheckExit {
	var out []CheckExit
	for _, e := range entries {
		if !e.Enabled || e.IsMaster() || !IsWireGuard(e.Outbound) {
			continue
		}
		out = append(out, checkExit(e))
	}
	return out
}

func checkExit(e XrayEntry) CheckExit {
	h := sha256.Sum256([]byte("emx-check:" + e.Name + ":" + e.Outbound))
	key := sanitizeKey(e.Name)
	return CheckExit{Name: e.Name, Tag: "out-" + key, User: "check-" + key, Pass: fmt.Sprintf("%x", h[:16])}
}

// IsWireGuard reports whether an outbound is WireGuard (WARP included).
func IsWireGuard(outbound string) bool {
	var ob struct {
		Protocol string `json:"protocol"`
	}
	return json.Unmarshal([]byte(outbound), &ob) == nil && strings.EqualFold(ob.Protocol, "wireguard")
}

// checkInbound is the loopback inbound and routing rules that let emx itself
// leave through any enabled entry or reverse tunnel by user name: the daemon to test its
// WireGuard exits, and `emx update` to reach GitHub when this box can't. nil
// without entries. haveOut holds the outbound tags of this config.
func checkInbound(entries []XrayEntry, inbounds []Inbound, haveOut map[string]bool) (map[string]any, []any) {
	var exits []CheckExit
	for _, e := range entries {
		if x := checkExit(e); e.Enabled && !e.IsReverse() && haveOut[x.Tag] {
			exits = append(exits, x)
		}
	}
	for _, in := range inbounds {
		if in.Enabled && in.IsTunnel() {
			exits = append(exits, TunnelCheck(in))
		}
	}
	var accounts, rules []any
	for _, x := range exits {
		accounts = append(accounts, map[string]any{"user": x.User, "pass": x.Pass})
		rules = append(rules, map[string]any{
			"type": "field", "inboundTag": []any{CheckTag}, "user": []any{x.User}, "outboundTag": x.Tag,
		})
	}
	if len(accounts) == 0 {
		return nil, nil
	}
	return map[string]any{
		"tag": CheckTag, "listen": "127.0.0.1", "port": CheckPort, "protocol": "socks",
		"settings": map[string]any{"auth": "password", "accounts": accounts, "udp": false},
	}, rules
}

// ExitProxy is a loopback socks proxy of the running xray that leaves through
// something other than this box's default route.
type ExitProxy struct {
	Name string // the entry or other egress it leaves through
	Addr string // host:port
	User string
	Pass string
}

// ExitProxies lists the ways out a generated config offers over loopback: each
// enabled entry and reverse tunnel through the check inbound, then socks inbounds aimed at
// something the check inbound doesn't reach (a VPN or an interface).
func ExitProxies(config []byte) ([]ExitProxy, error) {
	var cfg struct {
		Inbounds []struct {
			Tag      string `json:"tag"`
			Listen   string `json:"listen"`
			Port     int    `json:"port"`
			Protocol string `json:"protocol"`
			Settings struct {
				Accounts []struct {
					User string `json:"user"`
					Pass string `json:"pass"`
				} `json:"accounts"`
			} `json:"settings"`
		} `json:"inbounds"`
		Routing struct {
			Rules []struct {
				InboundTag  []string `json:"inboundTag"`
				User        []string `json:"user"`
				OutboundTag string   `json:"outboundTag"`
			} `json:"rules"`
		} `json:"routing"`
	}
	if err := json.Unmarshal(config, &cfg); err != nil {
		return nil, err
	}
	exitOf := func(inbound, user string) string {
		for _, r := range cfg.Routing.Rules {
			if slices.Contains(r.InboundTag, inbound) && (len(r.User) == 0 || slices.Contains(r.User, user)) {
				return r.OutboundTag
			}
		}
		return ""
	}
	var out []ExitProxy
	reached := map[string]bool{"": true, "direct": true, "block": true}
	for _, check := range []bool{true, false} {
		for _, in := range cfg.Inbounds {
			if in.Protocol != "socks" || in.Port == 0 || (in.Tag == CheckTag) != check {
				continue
			}
			host := in.Listen
			if host == "" || host == "0.0.0.0" || host == "::" {
				host = "127.0.0.1"
			}
			accounts := in.Settings.Accounts
			if len(accounts) == 0 {
				accounts = append(accounts, struct {
					User string `json:"user"`
					Pass string `json:"pass"`
				}{})
			}
			for _, a := range accounts {
				exit := exitOf(in.Tag, a.User)
				if reached[exit] {
					continue
				}
				reached[exit] = true
				out = append(out, ExitProxy{
					Name: strings.TrimPrefix(strings.TrimPrefix(exit, "out-"), "rev-"), Addr: net.JoinHostPort(host, strconv.Itoa(in.Port)),
					User: a.User, Pass: a.Pass,
				})
			}
		}
	}
	return out, nil
}
