package xray

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// VPN is a tunnel configured on this box that emx starts, stops and keeps up
// (see internal/vpn). Inbounds use it as target vpn:NAME.
type VPN struct {
	ID        uint   `gorm:"primaryKey" json:"-"`
	Name      string `gorm:"uniqueIndex;not null"`
	Kind      string `gorm:"not null"` // l2tp | openvpn | openconnect
	IPsecConn string // l2tp: conn in ipsec.conf
	LAC       string // l2tp: [lac NAME] in xl2tpd.conf
	Unit      string // openvpn, openconnect: systemd unit
	Config    string // openconnect: its config file
	// WantUp: keep it connected, across drops and daemon restarts.
	WantUp    bool
	CreatedAt time.Time `json:"-"`
	UpdatedAt time.Time `json:"-"`
}

// CreateVPN validates the name and inserts a VPN.
func (s *Store) CreateVPN(v *VPN) error {
	name, err := ValidName(v.Name)
	if err != nil {
		return err
	}
	v.Name = name
	return s.db.Create(v).Error
}

// ListVPNs returns every VPN by name.
func (s *Store) ListVPNs() ([]VPN, error) {
	var out []VPN
	return out, s.db.Order("name").Find(&out).Error
}

// GetVPNByName returns one VPN.
func (s *Store) GetVPNByName(name string) (*VPN, error) {
	var v VPN
	if err := s.db.First(&v, "name = ?", NormalizeName(name)).Error; err != nil {
		return nil, fmt.Errorf("no VPN named %q", name)
	}
	return &v, nil
}

// SetVPNWantUp records whether a VPN should be kept connected.
func (s *Store) SetVPNWantUp(id uint, up bool) error {
	return s.db.Model(&VPN{}).Where("id = ?", id).Update("want_up", up).Error
}

// DeleteVPN forgets a VPN.
func (s *Store) DeleteVPN(id uint) error { return s.db.Delete(&VPN{}, id).Error }

// Egress is the network interface an iface: or vpn: target leaves by.
type Egress struct {
	Up    bool // false: the target is blocked
	Iface string
	// Source, when set, is the address to send from. It makes the binding
	// fail closed: xray only logs a failed interface bind and dials anyway,
	// out of the default route, but a source address that is gone with its
	// interface fails the connection.
	Source string
}

// egressOutbound builds the outbound of an iface: or vpn: target.
func egressOutbound(tag string, e Egress) map[string]any {
	if !e.Up {
		return map[string]any{"tag": tag, "protocol": "blackhole"}
	}
	ob := map[string]any{
		"tag": tag, "protocol": "freedom",
		"streamSettings": map[string]any{"sockopt": map[string]any{"interface": e.Iface}},
	}
	if e.Source != "" {
		ob["sendThrough"] = e.Source
	}
	return ob
}

// VPNTag is the tag of the outbound that leaves through VPN name.
func VPNTag(name string) string { return "vpn-" + sanitizeKey(name) }

// CanonicalVia normalizes an entry's Via; "none" and "direct" mean "".
func CanonicalVia(via string) (string, error) {
	if via = strings.TrimSpace(via); via == "none" {
		return "", nil
	}
	kind, name, err := ParseTarget(via)
	switch {
	case err == nil && kind == TargetDirect:
		return "", nil
	case err != nil || (kind != KindVPN && kind != KindIface):
		return "", fmt.Errorf("bad way out %q (want vpn:NAME, iface:NAME or none)", via)
	}
	return kind + ":" + name, nil
}

// CheckVia reports why an outbound can't be bound to an interface.
func CheckVia(outboundJSON string) error {
	var ob struct {
		Protocol string `json:"protocol"`
	}
	if err := json.Unmarshal([]byte(outboundJSON), &ob); err != nil {
		return fmt.Errorf("outbound JSON: %w", err)
	}
	if strings.HasPrefix(strings.ToLower(ob.Protocol), "hysteria") {
		return fmt.Errorf("xray's hysteria client ignores socket options, so it can't be bound to an interface")
	}
	return nil
}

// BindOutbound makes an outbound leave by e, or nowhere while e is down.
func BindOutbound(outboundJSON string, e Egress) (string, error) {
	if !e.Up {
		return `{"protocol":"blackhole"}`, nil
	}
	var ob map[string]any
	if err := json.Unmarshal([]byte(outboundJSON), &ob); err != nil {
		return "", fmt.Errorf("outbound JSON: %w", err)
	}
	stream := obj(ob["streamSettings"])
	if stream == nil {
		stream = map[string]any{}
		ob["streamSettings"] = stream
	}
	bindStream(stream, e.Iface)
	if e.Source != "" {
		ob["sendThrough"] = e.Source
	}
	b, err := json.Marshal(ob)
	return string(b), err
}

// bindStream binds a stream to iface. xhttp can download over a second
// connection with stream settings of its own, which must be bound too.
func bindStream(stream map[string]any, iface string) {
	so := obj(stream["sockopt"])
	if so == nil {
		so = map[string]any{}
		stream["sockopt"] = so
	}
	so["interface"] = iface
	for _, key := range []string{"xhttpSettings", "splithttpSettings"} {
		set := obj(stream[key])
		for _, holder := range []map[string]any{set, obj(set["extra"])} {
			if down := obj(holder["downloadSettings"]); down != nil {
				bindStream(down, iface)
			}
		}
	}
}
