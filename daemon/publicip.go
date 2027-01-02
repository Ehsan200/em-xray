package daemon

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

// publicIPServices are queried in order until one returns a valid IP.
var publicIPServices = []string{
	"https://api.ipify.org",
	"https://ifconfig.me/ip",
	"https://icanhazip.com",
}

// detectPublicIP best-effort resolves this host's public IP by asking the given
// echo services in turn. Returns "" if none answer with a valid address.
func detectPublicIP(ctx context.Context, services []string) string {
	return publicIPVia(ctx, &http.Client{Timeout: 3 * time.Second}, services)
}

// publicIPVia is detectPublicIP as seen from wherever client leaves.
func publicIPVia(ctx context.Context, client *http.Client, services []string) string {
	for _, url := range services {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			continue
		}
		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64))
		resp.Body.Close()
		ip := strings.TrimSpace(string(body))
		if net.ParseIP(ip) != nil {
			return ip
		}
	}
	return ""
}

// The address is often on this server's own network card, which needs no
// internet access to read. Variables so tests don't depend on the machine.
var (
	routeIP = defaultRouteIP
	cardIP  = interfaceIP
)

// findPublicIP returns the address clients can reach this host at, "" when
// unknown. The echo services come second: a server behind NAT needs them, and a
// server without internet access can't use them. An address on some other card
// is the last resort, because it may not be the one that is routed here.
func findPublicIP(ctx context.Context, services []string) string {
	if ip := routeIP(); ip != "" {
		return ip
	}
	if ip := detectPublicIP(ctx, services); ip != "" {
		return ip
	}
	return cardIP()
}

// defaultRouteIP is the source address of this host's default route, "" when
// there is none or it isn't public. Connecting a UDP socket sends nothing.
func defaultRouteIP() string {
	c, err := net.Dial("udp4", "1.1.1.1:53")
	if err != nil {
		return ""
	}
	defer c.Close()
	return publicIPv4(c.LocalAddr().(*net.UDPAddr).IP)
}

// interfaceIP is the first public address on a network card. Point-to-point
// interfaces are VPN tunnels: their addresses don't lead here.
func interfaceIP() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&(net.FlagLoopback|net.FlagPointToPoint) != 0 {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok {
				if ip := publicIPv4(n.IP); ip != "" {
					return ip
				}
			}
		}
	}
	return ""
}

// reservedNets are not reachable from the internet, on top of the private,
// loopback and link-local ranges: "this network", carrier NAT, IETF and
// benchmark ranges, and class E.
var reservedNets = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
}

// publicIPv4 returns ip as text when it is a public IPv4 address, "" otherwise.
func publicIPv4(ip net.IP) string {
	a, ok := netip.AddrFromSlice(ip)
	a = a.Unmap()
	if !ok || !a.Is4() || !a.IsGlobalUnicast() || a.IsPrivate() {
		return ""
	}
	for _, p := range reservedNets {
		if p.Contains(a) {
			return ""
		}
	}
	return a.String()
}

const (
	// publicIPWait bounds how long an RPC waits for a lookup. CLI calls give up
	// after 3s, and a missing address only costs a placeholder in share links.
	publicIPWait = 1500 * time.Millisecond
	// publicIPRetry is how long a failed lookup is remembered before the next try.
	publicIPRetry = time.Minute
)

// publicIPLookup is one background detection. ip and ended are set before done
// is closed and must only be read after that.
type publicIPLookup struct {
	started time.Time
	done    chan struct{}
	ip      string
	ended   time.Time
}

// publicIP returns this host's detected public IP, looking it up on first use.
// The lookup runs in the background and callers share it: each waits at most
// until publicIPWait after it started, so a server that can't reach the echo
// services still answers promptly however many inbounds are listed. Returns ""
// when the address isn't known (yet); share links then carry the SERVER_IP
// placeholder.
func (s *Server) publicIP() string {
	l := s.publicIPLookup()
	select {
	case <-l.done:
		return l.ip
	default:
	}
	wait := time.NewTimer(time.Until(l.started.Add(publicIPWait)))
	defer wait.Stop()
	select {
	case <-l.done:
		return l.ip
	case <-wait.C:
		return ""
	}
}

// publicIPLookup returns the current lookup, starting one if there is none or
// the last one failed long enough ago.
func (s *Server) publicIPLookup() *publicIPLookup {
	s.pubMu.Lock()
	defer s.pubMu.Unlock()
	if l := s.pubLookup; l != nil {
		select {
		case <-l.done:
			if l.ip != "" || time.Since(l.ended) < publicIPRetry {
				return l
			}
		default:
			return l
		}
	}
	l := &publicIPLookup{started: time.Now(), done: make(chan struct{})}
	s.pubLookup = l
	services := publicIPServices
	go func() {
		l.ip = findPublicIP(context.Background(), services)
		l.ended = time.Now()
		close(l.done)
	}()
	return l
}
