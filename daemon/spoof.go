package daemon

import (
	"fmt"
	"log"
	"net"
	"strconv"
	"sync"

	"github.com/ehsan200/em-xray/core/xray"
	"github.com/ehsan200/em-xray/internal/spoof"
)

// An entry with a fake SNI is dialed through a local relay that shows the
// network that name first (internal/spoof). The relay leaves by the entry's
// Via, since xray only gets as far as loopback.

// spoofRelays are relays by key. A relay keeps its port while its route
// changes, so the xray config doesn't.
type spoofRelays struct {
	log  *log.Logger
	temp bool // for one test, disabled entries included

	mu sync.Mutex
	m  map[string]*spoof.Relay
}

func newSpoofRelays(logger *log.Logger, temp bool) *spoofRelays {
	return &spoofRelays{log: logger, temp: temp, m: map[string]*spoof.Relay{}}
}

// outbound returns e's outbound going through the relay called key.
func (p *spoofRelays) outbound(key string, e xray.XrayEntry, to xray.Egress) (string, error) {
	host, port, ok := xray.OutboundEndpoint(e.Outbound)
	if !ok {
		return "", fmt.Errorf("no server address")
	}
	if to.Iface == "" {
		to.Iface = xray.OutboundIface(e.Outbound)
	}
	method, sni, err := spoof.Parse(e.Spoof)
	if err != nil {
		return "", err
	}
	r := spoof.Route{Server: net.JoinHostPort(host, strconv.Itoa(port)), SNI: sni, Method: method, Iface: to.Iface, Source: to.Source}
	p.mu.Lock()
	defer p.mu.Unlock()
	l := p.m[key]
	if l != nil {
		l.SetRoute(r)
	} else {
		if l, err = spoof.Listen(r, p.log.Printf); err != nil {
			return "", fmt.Errorf("fake SNI relay: %w", err)
		}
		p.m[key] = l
	}
	return xray.ViaRelay(e.Outbound, l.Port())
}

// keep closes the relays of entries that no longer need one.
func (p *spoofRelays) keep(entries []xray.XrayEntry) {
	need := map[string]bool{}
	for _, e := range entries {
		if e.Enabled && !e.IsMaster() && e.Spoof != "" {
			need[relayKey(e)] = true
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, l := range p.m {
		if !need[k] {
			l.Close()
			delete(p.m, k)
		}
	}
}

func (p *spoofRelays) Close() { p.keep(nil) }

func relayKey(e xray.XrayEntry) string { return strconv.FormatUint(uint64(e.ID), 10) }
