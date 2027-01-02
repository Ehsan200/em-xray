package daemon

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"time"

	"golang.org/x/net/proxy"

	emxv1 "github.com/ehsan200/em-xray/api/emxv1"
	"github.com/ehsan200/em-xray/core/xray"
)

// Reverse tunnels (see core/xray/reverse.go for the two ends).

// checkReverseTarget validates where a tunnel's traffic leaves the external
// server and returns its stored form.
func (s *Server) checkReverseTarget(target string) (string, error) {
	canon, err := s.checkTarget(target)
	if err != nil {
		return "", err
	}
	if kind, _, _ := xray.ParseTarget(canon); kind == xray.TargetTunnel || kind == xray.KindReverse {
		return "", fmt.Errorf("the external server gives the final internet: its traffic can't leave by %q", canon)
	}
	return canon, nil
}

// EntrySetReverse changes where a reverse tunnel's traffic leaves, live.
func (s *Server) EntrySetReverse(_ context.Context, req *emxv1.EntryReverseRequest) (*emxv1.EntryReply, error) {
	e, err := s.store.GetEntry(uint(req.Id))
	if err != nil {
		return nil, err
	}
	if !e.IsReverse() {
		return nil, fmt.Errorf("entry %q is not a reverse tunnel", e.Name)
	}
	if e.Reverse, err = s.checkReverseTarget(req.Target); err != nil {
		return nil, err
	}
	return s.saveEntry(e)
}

// addTunnelFromCode creates the tunnel inbound described by a code made on the
// external server.
func (s *Server) addTunnelFromCode(code string) (*emxv1.InboundReply, error) {
	in, err := xray.InboundFromTunnelCode(code)
	if err != nil {
		return nil, err
	}
	if err := s.checkNewTunnel(*in); err != nil {
		return nil, err
	}
	if err := s.store.CreateInbound(in); err != nil {
		return nil, err
	}
	if err := s.sup.Reconcile(); err != nil {
		return nil, fmt.Errorf("stored, but reconcile failed: %w", err)
	}
	return &emxv1.InboundReply{Inbound: s.inboundInfo(*in)}, nil
}

// checkNewTunnel refuses a tunnel inbound that couldn't work here. The port
// matters more than for other inbounds: the other server already has it.
func (s *Server) checkNewTunnel(in xray.Inbound) error {
	if err := xray.CheckTunnelInbound(in); err != nil {
		return err
	}
	if _, err := s.store.GetInboundByName(in.Name); err == nil {
		return fmt.Errorf("this server already has an inbound named %q", in.Name)
	}
	return s.portFree(in)
}

// portFree refuses a chosen port that something on this server already has:
// one inbound xray can't open takes the whole config down.
func (s *Server) portFree(in xray.Inbound) error {
	if in.Port == 0 || xray.IsUnixInbound(in) {
		return nil
	}
	ins, err := s.store.ListInbounds()
	if err != nil {
		return err
	}
	for _, o := range ins {
		if o.Port == in.Port {
			return fmt.Errorf("port %d is already used by inbound %q on this server: choose another port", in.Port, o.Name)
		}
	}
	if in.Protocol == "hysteria" {
		return nil // UDP
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(in.Listen, strconv.Itoa(in.Port)))
	if err != nil {
		return fmt.Errorf("port %d can't be used on this server (%w): choose another port", in.Port, err)
	}
	return ln.Close()
}

// checkTunnelChange refuses turning a tunnel into a normal inbound or back:
// the client in the other server's hands would change meaning.
func checkTunnelChange(cur, next xray.Inbound) error {
	if cur.IsTunnel() != next.IsTunnel() {
		return fmt.Errorf("an inbound can't be changed to or from a reverse tunnel: remove it and add a new one")
	}
	if next.IsTunnel() {
		return xray.CheckTunnelInbound(next)
	}
	return nil
}

// tunnelFree refuses while an inbound still leaves by the tunnel.
func (s *Server) tunnelFree(name string) error {
	ins, err := s.store.ListInbounds()
	if err != nil {
		return err
	}
	for _, in := range ins {
		if in.Target == xray.KindReverse+":"+name {
			return fmt.Errorf("inbound %q leaves by this tunnel: change its target or remove it first", in.Name)
		}
	}
	return nil
}

// tunnelTestURLs are tried together: the external server's network may block one.
var tunnelTestURLs = []string{xray.DefaultProbeURL, "http://cp.cloudflare.com/generate_204"}

// probeAny fetches all urls at once through the check login and returns the
// first answer, or an error when none came.
func probeAny(ctx context.Context, auth *proxy.Auth, urls []string) (int, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		ms  int
		err error
	}
	results := make(chan result, len(urls))
	for _, u := range urls {
		go func() {
			ms, err := xray.ProbeSocks(ctx, xray.CheckPort, auth, xray.ProbeOptions{URL: u})
			results <- result{ms, err}
		}()
	}
	var err error
	for range urls {
		r := <-results
		if r.err == nil {
			return r.ms, nil
		}
		err = r.err
	}
	return 0, err
}

// TunnelTest fetches a URL through a tunnel, inside the running xray: it only
// works while the external server is connected and has internet.
func (s *Server) TunnelTest(ctx context.Context, req *emxv1.TunnelTestRequest) (*emxv1.TunnelTestReply, error) {
	in, err := s.store.GetInbound(uint(req.Id))
	if err != nil {
		return nil, err
	}
	if !in.IsTunnel() {
		return nil, fmt.Errorf("inbound %q is not a reverse tunnel", in.Name)
	}
	if !in.Enabled {
		return &emxv1.TunnelTestReply{Error: "the tunnel is disabled on this server"}, nil
	}
	x := xray.TunnelCheck(*in)
	auth := &proxy.Auth{User: x.User, Password: x.Pass}
	urls := tunnelTestURLs
	if req.Url != "" {
		urls = []string{req.Url}
	}
	ms, err := probeAny(ctx, auth, urls)
	if err != nil {
		return &emxv1.TunnelTestReply{Error: err.Error()}, nil
	}
	reply := &emxv1.TunnelTestReply{LatencyMs: int32(ms)}
	if req.Url == "" {
		d, err := proxy.SOCKS5("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(xray.CheckPort)), auth, proxy.Direct)
		if err != nil {
			return reply, nil
		}
		reply.ExitIp = publicIPVia(ctx, &http.Client{
			Timeout: 6 * time.Second, Transport: &http.Transport{DialContext: d.(proxy.ContextDialer).DialContext, DisableKeepAlives: true},
		}, publicIPServices)
	}
	return reply, nil
}
