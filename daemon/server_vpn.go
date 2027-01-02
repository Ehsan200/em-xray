package daemon

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	emxv1 "github.com/ehsan200/em-xray/api/emxv1"
	"github.com/ehsan200/em-xray/core/xray"
	"github.com/ehsan200/em-xray/internal/vpn"
)

func (s *Server) vpnInfo(v xray.VPN) *emxv1.VpnInfo {
	m := s.sup.vpn
	st := m.state(v.ID)
	m.mu.Lock()
	defer m.mu.Unlock()
	info := &emxv1.VpnInfo{
		Name: v.Name, Kind: v.Kind, Detail: tunnelOf(v).Describe(), WantUp: v.WantUp, Error: st.err,
	}
	switch {
	case st.busy:
		info.State = vpnConnecting
	case st.link.Up():
		info.State, info.Iface, info.Addr, info.Since = vpnConnected, st.link.Iface, st.link.Addr, st.since.Unix()
		info.DefaultRoute = m.host.TookDefaultRoute(st.link)
	case v.WantUp:
		info.State = vpnRetrying
		info.RetrySec = int32(max(0, time.Until(st.next).Seconds()))
	default:
		info.State = vpnStopped
	}
	return info
}

func (s *Server) vpnByName(name string) (*emxv1.VpnInfo, error) {
	v, err := s.store.GetVPNByName(name)
	if err != nil {
		return nil, err
	}
	return s.vpnInfo(*v), nil
}

// VpnList returns every VPN with its state, checked now.
func (s *Server) VpnList(ctx context.Context, _ *emxv1.Empty) (*emxv1.VpnListReply, error) {
	s.sup.vpn.refreshAll(ctx)
	vpns, err := s.store.ListVPNs()
	if err != nil {
		return nil, err
	}
	reply := &emxv1.VpnListReply{}
	for _, v := range vpns {
		reply.Vpns = append(reply.Vpns, s.vpnInfo(v))
	}
	return reply, nil
}

// vpnCandidates lists tunnels configured on this box that aren't added yet.
func (s *Server) vpnCandidates(ctx context.Context) ([]vpn.Candidate, error) {
	if err := vpnUsable(s.sup.vpn.host); err != nil {
		return nil, err
	}
	have, err := s.store.ListVPNs()
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(s.sup.vpn.host.Candidates(ctx), func(c vpn.Candidate) bool {
		return slices.ContainsFunc(have, func(v xray.VPN) bool { return tunnelOf(v) == c.Tunnel })
	}), nil
}

func (s *Server) VpnCandidates(ctx context.Context, _ *emxv1.Empty) (*emxv1.VpnCandidatesReply, error) {
	cands, err := s.vpnCandidates(ctx)
	if err != nil {
		return nil, err
	}
	reply := &emxv1.VpnCandidatesReply{}
	for _, c := range cands {
		reply.Candidates = append(reply.Candidates, &emxv1.VpnCandidate{Name: c.Name, Kind: c.Kind, Detail: c.Describe(), Note: c.Note})
	}
	return reply, nil
}

// VpnAdd puts a configured tunnel under emx's control. It doesn't connect it;
// one that is already up is kept up from now on.
func (s *Server) VpnAdd(ctx context.Context, req *emxv1.VpnAddRequest) (*emxv1.VpnInfo, error) {
	if req.Openconnect != "" {
		return s.vpnAddOpenConnect(req)
	}
	cands, err := s.vpnCandidates(ctx)
	if err != nil {
		return nil, err
	}
	from := req.From
	if from == "" {
		from = req.Name
	}
	var names []string
	for _, c := range cands {
		names = append(names, c.Name)
	}
	i := slices.Index(names, from)
	switch {
	case len(cands) == 0:
		return nil, fmt.Errorf("no VPN configured on this server that isn't added already (looked in /etc/ipsec.conf + /etc/xl2tpd/xl2tpd.conf, and for OpenVPN units)")
	case i < 0 && from == "" && len(cands) == 1:
		i = 0
	case i < 0 && from == "":
		return nil, fmt.Errorf("several VPNs are configured here, name one: %s", strings.Join(names, ", "))
	case i < 0:
		return nil, fmt.Errorf("no VPN %q configured on this server (found: %s)", from, strings.Join(names, ", "))
	}
	c := cands[i]
	v := xray.VPN{Name: req.Name, Kind: c.Kind, IPsecConn: c.IPsecConn, LAC: c.LAC, Unit: c.Unit}
	if v.Name == "" {
		v.Name = c.Name
	}
	if name, err := xray.ValidName(v.Name); err != nil {
		return nil, err
	} else if _, err := s.store.GetVPNByName(name); err == nil {
		return nil, fmt.Errorf("a VPN named %q already exists", name)
	}
	v.WantUp = s.sup.vpn.host.Link(ctx, c.Tunnel).Up()
	if err := s.store.CreateVPN(&v); err != nil {
		return nil, err
	}
	s.sup.vpn.refreshAll(ctx)
	return s.vpnInfo(v), nil
}

// vpnAddOpenConnect adds a VPN that runs from an openconnect config file.
func (s *Server) vpnAddOpenConnect(req *emxv1.VpnAddRequest) (*emxv1.VpnInfo, error) {
	h := s.sup.vpn.host
	if err := vpnUsable(h); err != nil {
		return nil, err
	}
	name, err := xray.ValidName(req.Name)
	if err != nil {
		return nil, fmt.Errorf("an openconnect VPN needs a name: %w", err)
	}
	if _, err := s.store.GetVPNByName(name); err == nil {
		return nil, fmt.Errorf("a VPN named %q already exists", name)
	}
	if err := h.CheckOpenConnect(req.Openconnect); err != nil {
		return nil, err
	}
	t := vpn.OpenConnect(name, req.Openconnect)
	if err := h.SetPassword(t, req.Password); err != nil {
		return nil, err
	}
	v := xray.VPN{Name: name, Kind: t.Kind, Unit: t.Unit, Config: t.Config}
	if err := s.store.CreateVPN(&v); err != nil {
		return nil, err
	}
	return s.vpnInfo(v), nil
}

// VpnSetPassword replaces the password of an openconnect VPN; it is used from
// the next connection on.
func (s *Server) VpnSetPassword(_ context.Context, req *emxv1.VpnPasswordRequest) (*emxv1.Empty, error) {
	v, err := s.store.GetVPNByName(req.Name)
	if err != nil {
		return nil, err
	}
	if v.Kind != vpn.KindOpenConnect {
		return nil, fmt.Errorf("%s keeps its password in its own configuration", v.Name)
	}
	if err := vpnUsable(s.sup.vpn.host); err != nil {
		return nil, err
	}
	return &emxv1.Empty{}, s.sup.vpn.host.SetPassword(tunnelOf(*v), req.Password)
}

// VpnRemove forgets a VPN and takes back what emx changed in its
// configuration. Its tunnel is left as it is, except for openconnect, whose
// service is emx's own.
func (s *Server) VpnRemove(ctx context.Context, req *emxv1.VpnNameRequest) (*emxv1.Empty, error) {
	v, err := s.store.GetVPNByName(req.Name)
	if err != nil {
		return nil, err
	}
	ins, err := s.store.ListInbounds()
	if err != nil {
		return nil, err
	}
	for _, in := range ins {
		if kind, name, _ := xray.ParseTarget(in.Target); kind == xray.KindVPN && name == v.Name {
			return nil, fmt.Errorf("inbound %q leaves by this VPN; change its target first", in.Name)
		}
	}
	ents, err := s.store.ListEntries()
	if err != nil {
		return nil, err
	}
	for _, e := range ents {
		if e.Reverse == xray.KindVPN+":"+v.Name {
			return nil, fmt.Errorf("reverse tunnel %q leaves by this VPN; change where it leaves first", e.Name)
		}
		if e.Via == xray.KindVPN+":"+v.Name {
			return nil, fmt.Errorf("entry %q leaves by this VPN; change that first (emx entry via %d none)", e.Name, e.ID)
		}
	}
	if err := s.sup.vpn.Remove(ctx, *v); err != nil {
		return nil, err
	}
	return &emxv1.Empty{}, nil
}

// VpnControl starts, stops or restarts a VPN and waits for the outcome.
func (s *Server) VpnControl(ctx context.Context, req *emxv1.VpnControlRequest) (*emxv1.VpnInfo, error) {
	if err := s.sup.vpn.Control(ctx, req.Name, req.Action, req.Services); err != nil {
		return nil, err
	}
	return s.vpnByName(req.Name)
}
