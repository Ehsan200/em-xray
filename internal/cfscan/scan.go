package cfscan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"slices"
	"sync"
	"syscall"
	"time"
)

// Scan defaults and limits.
const (
	DefaultRate    = 2000 // connection attempts per second
	MaxRate        = 10000
	DefaultTimeout = time.Second
)

// Options configures Scan.
type Options struct {
	Port    int
	Rate    int           // connection attempts per second; 0 => DefaultRate
	Timeout time.Duration // per address; 0 => DefaultTimeout
	Iface   string        // leave by this network interface; "" => default route
	// Progress, when set, is called about twice a second.
	Progress func(done, open int)
}

// Hit is an address that accepted a connection.
type Hit struct {
	Addr netip.Addr
	RTT  time.Duration // how long the TCP handshake took
}

// Scan tries a TCP connection to every address and returns the ones that
// accepted, fastest first. Cancelling ctx ends it early with what it has.
//
// It uses ordinary sockets, not raw packets: they follow the routing table,
// work on any interface type including PPP, and need no root.
func Scan(ctx context.Context, addrs []netip.Addr, o Options) ([]Hit, error) {
	if o.Rate <= 0 {
		o.Rate = DefaultRate
	}
	if o.Timeout <= 0 {
		o.Timeout = DefaultTimeout
	}
	d := net.Dialer{Timeout: o.Timeout, KeepAlive: -1}
	if o.Iface != "" {
		if _, err := net.InterfaceByName(o.Iface); err != nil {
			return nil, fmt.Errorf("network interface %q: %w", o.Iface, err)
		}
		d.Control = func(_, _ string, c syscall.RawConn) error {
			var bindErr error
			if err := c.Control(func(fd uintptr) { bindErr = bindToIface(int(fd), o.Iface) }); err != nil {
				return err
			}
			if bindErr != nil {
				return &localError{fmt.Errorf("bind to interface %s: %w", o.Iface, bindErr)}
			}
			return nil
		}
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var (
		mu      sync.Mutex
		hits    []Hit
		done    int
		lastErr error
		wg      sync.WaitGroup
	)
	dial := func(a netip.Addr) {
		start := time.Now()
		conn, err := d.DialContext(ctx, "tcp4", netip.AddrPortFrom(a, uint16(o.Port)).String())
		rtt := time.Since(start)
		if err == nil {
			// Reset instead of FIN: thousands of sockets in TIME_WAIT would
			// take conntrack entries from the traffic this box serves.
			_ = conn.(*net.TCPConn).SetLinger(0)
			conn.Close()
		} else if fatal := localFailure(err); fatal != nil {
			cancel(fatal)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		done++
		if err != nil {
			lastErr = err
			return
		}
		hits = append(hits, Hit{a, rtt})
	}

	report := func() {
		if o.Progress != nil {
			mu.Lock()
			d, n := done, len(hits)
			mu.Unlock()
			o.Progress(d, n)
		}
	}
	// One batch per tick keeps the rate without a timer per connection.
	const tick = 10 * time.Millisecond
	start, next := time.Now(), 0
	t := time.NewTicker(tick)
	defer t.Stop()
	lastReport := start
	for next < len(addrs) && ctx.Err() == nil {
		due := min(len(addrs), int(time.Since(start).Seconds()*float64(o.Rate))+1)
		// After a stall, don't make up for lost time in one burst.
		if burst := o.Rate / 10; due-next > burst+1 {
			start = start.Add(time.Duration(float64(due-next-burst-1) / float64(o.Rate) * float64(time.Second)))
			due = next + burst + 1
		}
		for ; next < due; next++ {
			wg.Add(1)
			go func(a netip.Addr) { defer wg.Done(); dial(a) }(addrs[next])
		}
		if time.Since(lastReport) > 500*time.Millisecond {
			lastReport = time.Now()
			report()
		}
		select {
		case <-ctx.Done():
		case <-t.C:
		}
	}
	wg.Wait()
	report()
	var le *localError
	if errors.As(context.Cause(ctx), &le) {
		return nil, le
	}
	if len(hits) == 0 && lastErr != nil && ctx.Err() == nil {
		return nil, fmt.Errorf("none of %d addresses answered on port %d (last error: %w)", done, o.Port, lastErr)
	}
	slices.SortFunc(hits, func(a, b Hit) int { return int(a.RTT - b.RTT) })
	return hits, nil
}

// localError is a failure of this box, not of the address: every further
// attempt would fail the same way, so the scan stops instead of reporting
// working addresses as dead.
type localError struct{ err error }

func (e *localError) Error() string { return e.err.Error() }
func (e *localError) Unwrap() error { return e.err }

func localFailure(err error) error {
	var le *localError
	if errors.As(err, &le) {
		return le
	}
	for _, e := range []error{syscall.EMFILE, syscall.ENFILE, syscall.ENOBUFS, syscall.ENOMEM, syscall.EADDRNOTAVAIL} {
		if errors.Is(err, e) {
			return &localError{fmt.Errorf("this box ran out of sockets (%w); try a lower rate", e)}
		}
	}
	return nil
}

// Spread returns the first n hits with at most one per /24, topped up with the
// rest if there aren't enough subnets: n neighbours would pass or fail together.
func Spread(hits []Hit, n int) []Hit {
	var out, rest []Hit
	seen := map[netip.Prefix]bool{}
	for _, h := range hits {
		p, _ := h.Addr.Prefix(24)
		if seen[p] {
			rest = append(rest, h)
			continue
		}
		seen[p] = true
		out = append(out, h)
	}
	out = append(out, rest...)
	return out[:min(n, len(out))]
}

// WriteJSON writes hits in the layout of masscan -oJ, so tools that read that
// (ParseList included) can read this.
func WriteJSON(w io.Writer, hits []Hit, port int) error {
	if _, err := io.WriteString(w, "[\n"); err != nil {
		return err
	}
	for i, h := range hits {
		rec, err := json.Marshal(map[string]any{
			"ip": h.Addr.String(), "rtt_ms": h.RTT.Milliseconds(),
			"ports": []any{map[string]any{"port": port, "proto": "tcp", "status": "open"}},
		})
		if err != nil {
			return err
		}
		sep := ","
		if i == len(hits)-1 {
			sep = ""
		}
		if _, err := fmt.Fprintf(w, "%s%s\n", rec, sep); err != nil {
			return err
		}
	}
	_, err := io.WriteString(w, "]\n")
	return err
}
