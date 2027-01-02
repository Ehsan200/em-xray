package selfupdate

import (
	"bytes"
	"context"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	retryWait = time.Millisecond
	os.Exit(m.Run())
}

// flakyServer serves blob with range support, but cuts every connection after
// perConn bytes. edit may change a response's headers before they are sent.
func flakyServer(t *testing.T, blob []byte, perConn int, edit func(req int32, h http.Header)) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var reqs atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, off, code := reqs.Add(1), 0, http.StatusOK
		if v, ok := strings.CutPrefix(r.Header.Get("Range"), "bytes="); ok {
			off, _ = strconv.Atoi(strings.TrimSuffix(v, "-"))
			code = http.StatusPartialContent
			w.Header().Set("Content-Range", "bytes "+strconv.Itoa(off)+"-"+strconv.Itoa(len(blob)-1)+"/"+strconv.Itoa(len(blob)))
		}
		w.Header().Set("ETag", `"a"`)
		w.Header().Set("Content-Length", strconv.Itoa(len(blob)-off))
		if edit != nil {
			edit(n, w.Header())
		}
		w.WriteHeader(code)
		end := min(off+perConn, len(blob))
		_, _ = w.Write(blob[off:end])
		if end < len(blob) {
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler) // drop the connection mid-body
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &reqs
}

func randomPayload(n int) []byte {
	b := make([]byte, n) // random, so the archive stays about this size
	rand.New(rand.NewSource(1)).Read(b)
	return b
}

// A proxy that cuts every transfer part-way must not keep an update from
// finishing, even when it takes more drops than maxTries.
func TestDownloadResumesAfterDrops(t *testing.T) {
	payload := randomPayload(1 << 20)
	srv, reqs := flakyServer(t, tarGz(t, payload), 100<<10, nil)
	var got bytes.Buffer
	if err := download(context.Background(), srv.Client(), srv.URL, nil, 5*time.Second, &got); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Bytes(), payload) {
		t.Fatalf("payload differs: got %d bytes, want %d", got.Len(), len(payload))
	}
	if n := reqs.Load(); n <= maxTries {
		t.Fatalf("only %d connections; the test should need more than %d", n, maxTries)
	}
}

func TestDownloadRefusesToSpliceAnotherFile(t *testing.T) {
	blob := tarGz(t, randomPayload(300<<10))
	for name, edit := range map[string]func(int32, http.Header){
		"etag changed": func(n int32, h http.Header) {
			if n > 1 {
				h.Set("ETag", `"b"`)
			}
		},
		"wrong offset": func(n int32, h http.Header) {
			if n > 1 {
				h.Set("Content-Range", "bytes 5-9/10")
			}
		},
	} {
		srv, reqs := flakyServer(t, blob, 100<<10, edit)
		if err := download(context.Background(), srv.Client(), srv.URL, nil, 5*time.Second, io.Discard); err == nil {
			t.Errorf("%s: accepted", name)
		}
		if n := reqs.Load(); n != 2 {
			t.Errorf("%s: %d requests, want 2 (no retry)", name, n)
		}
	}
}

func TestDownloadChecksArchiveChecksum(t *testing.T) {
	blob := tarGz(t, randomPayload(64<<10))
	blob[len(blob)-6] ^= 0xff // inside the gzip trailer
	srv, _ := flakyServer(t, blob, len(blob), nil)
	if err := download(context.Background(), srv.Client(), srv.URL, nil, 5*time.Second, io.Discard); err == nil {
		t.Fatal("damaged archive accepted")
	}
}

func TestDownloadGivesUp(t *testing.T) {
	for _, c := range []struct {
		status int
		want   int32
	}{{http.StatusBadGateway, maxTries}, {http.StatusNotFound, 1}} {
		var reqs atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			reqs.Add(1)
			w.WriteHeader(c.status)
		}))
		err := download(context.Background(), srv.Client(), srv.URL, nil, 5*time.Second, io.Discard)
		srv.Close()
		if err == nil || !strings.Contains(err.Error(), strconv.Itoa(c.status)) {
			t.Errorf("status %d: err = %v", c.status, err)
		}
		if n := reqs.Load(); n != c.want {
			t.Errorf("status %d: %d requests, want %d", c.status, n, c.want)
		}
	}
}

func TestLatestRetriesDroppedConnection(t *testing.T) {
	var reqs atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if reqs.Add(1) < 3 {
			panic(http.ErrAbortHandler)
		}
		_, _ = io.WriteString(w, `{"tag_name":"v1.2.3"}`)
	}))
	defer srv.Close()
	rel, err := latest(context.Background(), srv.Client(), srv.URL)
	if err != nil || rel.Tag != "v1.2.3" {
		t.Fatalf("latest = %+v, %v", rel, err)
	}
}
