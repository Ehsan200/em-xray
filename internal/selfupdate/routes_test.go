package selfupdate

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func deadRoute(name string) Route {
	return Route{Name: name, rt: roundTrip(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("unreachable")
	})}
}

// cutRoute reaches the server but breaks every body off after n bytes.
func cutRoute(name string, n int64) Route {
	tr := &http.Transport{} // not the default one, which reads the proxy environment
	return Route{Name: name, rt: roundTrip(func(r *http.Request) (*http.Response, error) {
		resp, err := tr.RoundTrip(r)
		if err == nil {
			resp.Body = struct {
				io.Reader
				io.Closer
			}{io.MultiReader(io.LimitReader(resp.Body, n), errReader{}), resp.Body}
		}
		return resp, err
	})}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

// With GitHub blocked directly, the update goes out through the configs that
// work, and switching between them mid-download keeps what has arrived.
func TestAutoFallsBackToOwnConfigs(t *testing.T) {
	payload := randomPayload(1 << 20)
	assets, _ := flakyServer(t, tarGz(t, payload), 1<<30, nil)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"tag_name":"v1.2.3"}`)
	}))
	defer api.Close()
	asked := 0
	var log []string
	c := &http.Client{Transport: &failover{
		routes: []Route{deadRoute("direct")},
		more: func(context.Context) []Route {
			asked++
			return []Route{deadRoute("x"), cutRoute("a", 200<<10), cutRoute("b", 200<<10)}
		},
		notify:   func(s string) { log = append(log, s) },
		probeURL: api.URL,
	}}
	rel, err := latest(context.Background(), c, api.URL)
	if err != nil || rel.Tag != "v1.2.3" {
		t.Fatalf("latest = %+v, %v", rel, err)
	}
	var got bytes.Buffer
	if err := download(context.Background(), c, assets.URL, nil, 5*time.Second, &got); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Bytes(), payload) {
		t.Fatal("payload differs")
	}
	if asked != 1 {
		t.Errorf("configs listed %d times, want 1", asked)
	}
	all := strings.Join(log, "|")
	if !strings.Contains(all, "using a") || !strings.Contains(all, "using b") || strings.Contains(all, "using x") {
		t.Errorf("moves = %v, want both a and b and never x", log)
	}
}

func TestAutoLeavesConfigsAloneWhenDirectWorks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"tag_name":"v1.2.3"}`)
	}))
	defer srv.Close()
	c, err := NewAutoClient(func(context.Context) []Route { t.Error("configs used"); return nil }, nil)
	if err != nil {
		t.Fatal(err)
	}
	// net/http reads the proxy environment once per process; leave that to the
	// test that is about it.
	c.Transport.(*failover).routes[0].rt.(*http.Transport).Proxy = nil
	if _, err := latest(context.Background(), c, srv.URL); err != nil {
		t.Fatal(err)
	}
}
