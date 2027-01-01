package spoof

import (
	"bytes"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"
)

// sniOf lets crypto/tls read the name in a ClientHello.
func sniOf(t *testing.T, hello []byte) string {
	t.Helper()
	a, b := net.Pipe()
	defer a.Close()
	go func() { _, _ = a.Write(hello); _, _ = io.Copy(io.Discard, a) }()
	var name string
	stop := errors.New("seen")
	_ = b.SetDeadline(time.Now().Add(5 * time.Second))
	_ = tls.Server(b, &tls.Config{GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
		name = h.ServerName
		return nil, stop
	}}).Handshake()
	return name
}

func TestClientHello(t *testing.T) {
	h, err := ClientHello("www.example.com")
	if err != nil {
		t.Fatal(err)
	}
	if got := sniOf(t, h); got != "www.example.com" {
		t.Errorf("names %q", got)
	}
	if len(h) > 1200 {
		t.Errorf("%d bytes don't fit one packet on a VPN", len(h))
	}
}

func TestSegment(t *testing.T) {
	for i := range 4 {
		stamped, md5 := i&1 != 0, i&2 != 0
		for _, payload := range []string{"even", "odd"} {
			s := segment{src: netip.MustParseAddrPort("10.0.0.2:4000"), dst: netip.MustParseAddrPort("192.0.2.1:443"),
				seq: 100, ack: 7, stamped: stamped, stamp: 9, md5: md5, ttl: 5, payload: []byte(payload)}
			b := s.marshal()
			if !bytes.HasSuffix(b, s.payload) || int(b[2])<<8|int(b[3]) != len(b) || b[8] != 5 || len(b) != 20+int(b[32]>>4)*4+len(payload) {
				t.Errorf("malformed packet % x", b)
			}
			// Summed with its checksum in place, a correct segment gives zero.
			if c := tcpChecksum([4]byte(b[12:16]), [4]byte(b[16:20]), b[20:]); c != 0 {
				t.Errorf("stamped %v, %q: checksum off by %#x", stamped, payload, c)
			}
		}
	}
}

func echoServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				b, _ := io.ReadAll(c)
				_, _ = c.Write(b)
				c.Close()
			}()
		}
	}()
	return ln.Addr().String()
}

// roundTrip sends msg, ends its side, and returns all that comes back.
func roundTrip(t *testing.T, port int, msg []byte) []byte {
	t.Helper()
	c, err := net.DialTCP("tcp4", nil, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	_, _ = c.Write(msg)
	_ = c.CloseWrite()
	b, _ := io.ReadAll(c)
	return b
}

func TestRelay(t *testing.T) {
	l, err := Listen(Route{Server: echoServer(t), SNI: "www.example.com"}, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	l.send = func(_ *net.TCPConn, p []byte, _ Route) error {
		if got := sniOf(t, p); got != "www.example.com" {
			t.Errorf("showed %q", got)
		}
		return nil
	}
	msg := bytes.Repeat([]byte("data"), 1<<18)
	if got := roundTrip(t, l.Port(), msg); !bytes.Equal(got, msg) {
		t.Errorf("%d of %d bytes came back", len(got), len(msg))
	}
	l.send = func(*net.TCPConn, []byte, Route) error { return errors.New("no") }
	if got := roundTrip(t, l.Port(), []byte("secret")); len(got) != 0 {
		t.Error("carried on after the fake name couldn't be sent")
	}
}

// With the real injection the server must see its data and nothing else.
func TestInjectedPacketIsIgnoredByServer(t *testing.T) {
	if err := Supported(); err != nil {
		t.Skip(err)
	}
	for _, m := range []Method{{Kind: "auto"}, {Kind: "ts"}, {Kind: "md5"}, {Kind: "seq"}} {
		t.Run(m.Kind, func(t *testing.T) {
			if m.Kind == "md5" && !knowsMD5() {
				t.Skip("this kernel has no TCP MD5 signatures")
			}
			l, err := Listen(Route{Server: echoServer(t), SNI: "www.example.com", Method: m}, t.Logf)
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			for range 20 {
				msg := bytes.Repeat([]byte("data"), 50000)
				if got := roundTrip(t, l.Port(), msg); !bytes.Equal(got, msg) {
					t.Fatalf("%d of %d bytes came back", len(got), len(msg))
				}
			}
		})
	}
}

func TestParse(t *testing.T) {
	for in, want := range map[string]Method{"a.com": {Kind: "auto"}, "ts:a.com": {Kind: "ts"}, "md5:a.com": {Kind: "md5"}, "seq:a.com": {Kind: "seq"}, "ttl8:a.com": {Kind: "ttl", TTL: 8}} {
		if m, sni, err := Parse(in); err != nil || m != want || sni != "a.com" {
			t.Errorf("%s: %v %q %v", in, m, sni, err)
		}
	}
	for _, in := range []string{"ttl:a.com", "ttl0:a.com", "ttl99:a.com", "x:a.com"} {
		if _, _, err := Parse(in); err == nil {
			t.Errorf("%s accepted", in)
		}
	}
}
