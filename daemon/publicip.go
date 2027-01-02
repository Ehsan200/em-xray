package daemon

import (
	"context"
	"io"
	"net"
	"net/http"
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
		l.ip = detectPublicIP(context.Background(), services)
		l.ended = time.Now()
		close(l.done)
	}()
	return l
}
