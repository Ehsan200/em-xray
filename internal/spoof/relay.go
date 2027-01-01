// Package spoof hides which site a TLS connection is for from a network that
// filters by server name. It relays a local port to the real server, and ahead
// of the first data sends one forged packet on the same connection: a TLS
// ClientHello naming an allowed site. The filter reads that one; the server
// must not, and a Method says what makes it drop the packet:
//
//	ts    a timestamp from the past. The sequence number is the right one, so a
//	      filter that follows the connection is fooled too.
//	md5   the same with a TCP MD5 signature nobody asked for. Servers whose
//	      kernel doesn't know such signatures do read it.
//	auto  both of these, either of which is enough.
//	ttlN  the packet dies of its hop limit before the server.
//	seq   a sequence number the server already has. Filters that check sequence
//	      numbers ignore it as well.
package spoof

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const dialTimeout = 10 * time.Second

// Method is how the server is kept from reading the forged packet.
type Method struct {
	Kind string // auto | ts | md5 | ttl | seq
	TTL  int    // ttl: hop limit
}

// Parse splits an entry's setting, "[method:]domain", with auto the default and
// ttl written as ttlN.
func Parse(setting string) (Method, string, error) {
	kind, sni, ok := strings.Cut(setting, ":")
	if !ok {
		return Method{Kind: "auto"}, setting, nil
	}
	if n, isTTL := strings.CutPrefix(kind, "ttl"); isTTL {
		ttl, err := strconv.Atoi(n)
		if err != nil || ttl < 1 || ttl > 64 {
			return Method{}, "", fmt.Errorf("bad hop limit in %q (want ttl1 to ttl64)", setting)
		}
		return Method{Kind: "ttl", TTL: ttl}, sni, nil
	}
	if !slices.Contains([]string{"auto", "ts", "md5", "seq"}, kind) {
		return Method{}, "", fmt.Errorf("unknown method %q (want auto, ts, md5, ttlN or seq)", kind)
	}
	return Method{Kind: kind}, sni, nil
}

// Route is where a relay leads.
type Route struct {
	Server string // host:port
	SNI    string // the name to show
	Method Method
	Iface  string // network interface to leave by; "" => default route
	Source string // local IPv4 address; "" => any
}

// Relay is a local port that leads to a server behind a forged ClientHello.
type Relay struct {
	ln    net.Listener
	route atomic.Pointer[Route]
	logf  func(string, ...any)
	send  func(c *net.TCPConn, payload []byte, r Route) error

	mu      sync.Mutex
	conns   map[net.Conn]struct{}
	closed  bool
	lastErr string
}

// Listen opens a relay on a free loopback port.
func Listen(r Route, logf func(string, ...any)) (*Relay, error) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	l := &Relay{ln: ln, logf: logf, send: inject, conns: map[net.Conn]struct{}{}}
	l.route.Store(&r)
	go l.serve()
	return l, nil
}

// Port is the loopback port to connect to.
func (l *Relay) Port() int { return l.ln.Addr().(*net.TCPAddr).Port }

// SetRoute changes where new connections go.
func (l *Relay) SetRoute(r Route) { l.route.Store(&r) }

// Close stops the relay and everything going through it.
func (l *Relay) Close() {
	_ = l.ln.Close()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	for c := range l.conns {
		_ = c.Close()
	}
}

func (l *Relay) serve() {
	for {
		c, err := l.ln.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			time.Sleep(50 * time.Millisecond) // e.g. out of file descriptors for now
			continue
		}
		go l.handle(c)
	}
}

func (l *Relay) track(c net.Conn) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		_ = c.Close()
		return false
	}
	l.conns[c] = struct{}{}
	return true
}

func (l *Relay) drop(c net.Conn) {
	_ = c.Close()
	l.mu.Lock()
	delete(l.conns, c)
	l.mu.Unlock()
}

func (l *Relay) handle(local net.Conn) {
	if !l.track(local) {
		return
	}
	defer l.drop(local)
	r := *l.route.Load()
	remote, err := l.connect(r)
	l.report(r, err)
	if err != nil {
		return
	}
	if !l.track(remote) {
		return
	}
	defer l.drop(remote)
	done := make(chan struct{})
	go func() {
		defer close(done)
		pipe(remote, local)
	}()
	pipe(local, remote)
	<-done
}

// pipe copies one direction and passes its end on.
func pipe(dst, src net.Conn) {
	_, err := io.Copy(dst, src)
	if t, ok := dst.(*net.TCPConn); ok && err == nil {
		_ = t.CloseWrite()
		return
	}
	// A broken connection ends both directions.
	_ = dst.Close()
	_ = src.Close()
}

// connect dials the server and shows the network the fake name. Without that
// the connection is dropped: going on would reveal the real one.
func (l *Relay) connect(r Route) (net.Conn, error) {
	hello, err := ClientHello(r.SNI)
	if err != nil {
		return nil, err
	}
	d := net.Dialer{Timeout: dialTimeout, Control: bindControl(r.Iface)}
	if r.Source != "" {
		d.LocalAddr = &net.TCPAddr{IP: net.ParseIP(r.Source)}
	}
	c, err := d.DialContext(context.Background(), "tcp4", r.Server)
	if err != nil {
		return nil, err
	}
	if err := l.send(c.(*net.TCPConn), hello, r); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("send the fake SNI: %w", err)
	}
	return c, nil
}

// report logs a failure once, not per connection.
func (l *Relay) report(r Route, err error) {
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	l.mu.Lock()
	changed := msg != l.lastErr && !l.closed
	l.lastErr = msg
	l.mu.Unlock()
	if changed && msg != "" && l.logf != nil {
		l.logf("fake SNI relay to %s: %s", r.Server, msg)
	}
}

// ClientHello returns a TLS ClientHello record for name, small enough for one
// packet.
func ClientHello(name string) ([]byte, error) {
	ours, theirs := net.Pipe()
	defer ours.Close()
	defer theirs.Close()
	deadline := time.Now().Add(5 * time.Second)
	_ = ours.SetDeadline(deadline)
	_ = theirs.SetDeadline(deadline)
	go func() {
		// X25519 alone: a post-quantum key share wouldn't fit one packet.
		_ = tls.Client(theirs, &tls.Config{
			ServerName: name, MinVersion: tls.VersionTLS12,
			CurvePreferences: []tls.CurveID{tls.X25519}, NextProtos: []string{"h2", "http/1.1"},
		}).Handshake()
	}()
	head := make([]byte, 5)
	if _, err := io.ReadFull(ours, head); err != nil {
		return nil, fmt.Errorf("build ClientHello: %w", err)
	}
	rec := make([]byte, 5+int(binary.BigEndian.Uint16(head[3:])))
	copy(rec, head)
	if _, err := io.ReadFull(ours, rec[5:]); err != nil {
		return nil, fmt.Errorf("build ClientHello: %w", err)
	}
	return rec, nil
}
