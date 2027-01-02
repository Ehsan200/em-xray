package selfupdate

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"
)

// Direct gets less patience than an explicit proxy: where GitHub is filtered
// its packets usually just vanish, and there are other routes to try.
const (
	directDialTimeout = 6 * time.Second
	directTLSTimeout  = 8 * time.Second
	routeProbeTimeout = 12 * time.Second // for a route to show it reaches GitHub
	routeProbeGrace   = 2 * time.Second  // for the others, once one has
)

// Route is one way to reach GitHub.
type Route struct {
	Name string
	rt   http.RoundTripper
}

// ProxyRoute is a route through a proxy (see NewClient for the arguments).
func ProxyRoute(name, proxy, user, pass string) (Route, error) {
	tr, err := newTransport(proxy, user, pass)
	if err != nil {
		return Route{}, err
	}
	return Route{Name: name, rt: tr}, nil
}

// NewAutoClient goes to GitHub directly and, once that fails, through the
// routes more returns. They are tested then, and only then; the ones that
// reach GitHub are used in the order they answered, moving on to the next
// whenever one drops. notify, if non-nil, is told about each move.
func NewAutoClient(more func(context.Context) []Route, notify func(string)) (*http.Client, error) {
	tr, err := newTransport("", "", "")
	if err != nil {
		return nil, err
	}
	tr.DialContext = (&net.Dialer{Timeout: directDialTimeout, KeepAlive: 30 * time.Second}).DialContext
	tr.TLSHandshakeTimeout = directTLSTimeout
	if notify == nil {
		notify = func(string) {}
	}
	return &http.Client{Transport: &failover{
		routes: []Route{{Name: "a direct connection", rt: tr}}, more: more, notify: notify, probeURL: latestURL,
	}}, nil
}

// failover sends requests over the current route and moves to another when a
// request or its body fails. It doesn't repeat the request itself: its users
// (latest, resumeReader) retry, and land on the new route.
type failover struct {
	mu       sync.Mutex
	routes   []Route
	cur      int
	gen      int  // counts moves, so a late failure of an old route isn't held against the new one
	failed   bool // the current route failed; move before the next request
	more     func(context.Context) []Route
	notify   func(string)
	probeURL string
}

func (f *failover) RoundTrip(req *http.Request) (*http.Response, error) {
	r, gen, others := f.route(req.Context())
	resp, err := r.rt.RoundTrip(req)
	if err != nil {
		f.fail(gen)
		return nil, err
	}
	// A filter's block page, or GitHub's rate limit on a shared exit address:
	// another route may well do better.
	if others && (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500) {
		resp.Body.Close()
		f.fail(gen)
		return nil, fmt.Errorf("%s through %s", resp.Status, r.Name)
	}
	resp.Body = &routeBody{ReadCloser: resp.Body, failed: func() { f.fail(gen) }}
	return resp, nil
}

// route picks the route for the next request and reports whether there are, or
// may be, others.
func (f *failover) route(ctx context.Context) (r Route, gen int, others bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failed {
		f.failed = false
		f.gen++
		before := f.routes[f.cur].Name
		if f.more != nil {
			more := f.more
			f.more = nil
			f.notify("GitHub isn't reachable over " + before + "; testing your configs…")
			found := reachable(ctx, more(ctx), f.probeURL)
			if len(found) > 0 {
				f.routes, f.cur = found, 0
			} else {
				f.notify("none of your configs reaches it either")
			}
		} else {
			f.cur = (f.cur + 1) % len(f.routes)
		}
		if now := f.routes[f.cur].Name; now != before {
			f.notify("using " + now)
		}
	}
	return f.routes[f.cur], f.gen, f.more != nil || len(f.routes) > 1
}

func (f *failover) fail(gen int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if gen == f.gen {
		f.failed = true
	}
}

// reachable tests all routes at once and returns the ones that fetch url, in
// the order they finished.
func reachable(ctx context.Context, routes []Route, url string) []Route {
	ctx, cancel := context.WithTimeout(ctx, routeProbeTimeout)
	defer cancel()
	ok := make(chan *Route, len(routes))
	for _, r := range routes {
		go func() {
			if _, err := fetchRelease(ctx, &http.Client{Transport: r.rt}, url); err != nil {
				ok <- nil
				return
			}
			ok <- &r
		}()
	}
	var out []Route
	var grace <-chan time.Time
	for range routes {
		select {
		case r := <-ok:
			if r == nil {
				continue
			}
			if out = append(out, *r); grace == nil {
				grace = time.After(routeProbeGrace)
			}
		case <-grace:
			return out
		}
	}
	return out
}

// routeBody reports a body that breaks off.
type routeBody struct {
	io.ReadCloser
	failed func()
}

func (b *routeBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF {
		b.failed()
	}
	return n, err
}
