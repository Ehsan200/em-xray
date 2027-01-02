package selfupdate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// maxTries is how many attempts in a row may fail without a single new byte
// before a fetch gives up. Any progress starts the count again.
const maxTries = 6

// retryWait is the pause after the first failed attempt; it doubles from there.
var retryWait = time.Second

// permanentError is a failure that trying again can't fix.
type permanentError struct{ error }

func (e permanentError) Unwrap() error { return e.error }

// pause waits before attempt number tries+1, or returns early with ctx's error.
func pause(ctx context.Context, tries int) error {
	t := time.NewTimer(retryWait << (tries - 1))
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// statusErr classifies an unwanted HTTP status: server trouble and rate limits
// may pass, anything else won't.
func statusErr(what string, resp *http.Response) error {
	err := fmt.Errorf("%s: %s", what, resp.Status)
	if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusRequestTimeout {
		return err
	}
	return permanentError{err}
}

// resumeReader reads url as one continuous stream over as many connections as
// it takes: when one drops or goes silent for stallAfter, it reconnects and
// asks for the rest. The link to GitHub is often a proxy that cuts long
// transfers, where a download that starts over each time never finishes.
type resumeReader struct {
	ctx        context.Context
	client     *http.Client
	url        string
	stallAfter time.Duration
	report     func(done, total int64)

	done    int64
	total   int64 // -1 when the server doesn't say
	etag    string
	tries   int // failed attempts since the last byte
	lastRep time.Time

	body    io.ReadCloser // nil between connections
	cancel  context.CancelCauseFunc
	connCtx context.Context
	stall   *time.Timer
}

var errStalled = errors.New("download stalled")

func (r *resumeReader) Read(b []byte) (int, error) {
	for {
		if r.total >= 0 && r.done >= r.total {
			return 0, io.EOF
		}
		if r.body == nil {
			if err := r.connect(); err != nil {
				if err = r.failed(err); err != nil {
					return 0, err
				}
				continue
			}
		}
		n, err := r.body.Read(b)
		if n > 0 {
			r.done += int64(n)
			r.tries = 0
			r.stall.Reset(r.stallAfter)
			if r.report != nil && time.Since(r.lastRep) >= time.Second {
				r.lastRep = time.Now()
				r.report(r.done, r.total)
			}
			return n, nil // an error that came along shows up again on the next read
		}
		if err == io.EOF && r.total < 0 {
			return 0, io.EOF
		}
		if err == nil {
			continue
		}
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		if err = r.failed(err); err != nil {
			return 0, err
		}
	}
}

// connect opens a connection positioned at r.done.
func (r *resumeReader) connect() error {
	r.connCtx, r.cancel = context.WithCancelCause(r.ctx)
	cancel := r.cancel
	r.stall = time.AfterFunc(r.stallAfter, func() { cancel(errStalled) })

	req, err := http.NewRequestWithContext(r.connCtx, http.MethodGet, r.url, nil)
	if err != nil {
		return permanentError{err}
	}
	if r.done > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", r.done))
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return err
	}
	if err := r.accept(resp); err != nil {
		resp.Body.Close()
		return err
	}
	r.body = resp.Body
	return nil
}

// accept checks that resp continues the stream where it broke off, so a part
// of something else is never spliced in.
func (r *resumeReader) accept(resp *http.Response) error {
	etag := resp.Header.Get("ETag")
	if r.done == 0 {
		if resp.StatusCode != http.StatusOK {
			return statusErr("download", resp)
		}
		r.total, r.etag = resp.ContentLength, etag
		return nil
	}
	switch resp.StatusCode {
	case http.StatusPartialContent:
	case http.StatusOK:
		return permanentError{errors.New("connection dropped and the server can't resume the download")}
	default:
		return statusErr("resume download", resp)
	}
	if cr := resp.Header.Get("Content-Range"); !strings.HasPrefix(cr, fmt.Sprintf("bytes %d-", r.done)) {
		return permanentError{fmt.Errorf("resume download: asked for byte %d, got %q", r.done, cr)}
	}
	if etag != r.etag {
		return permanentError{errors.New("the release file changed during the download; run the update again")}
	}
	return nil
}

// failed drops the current connection and waits before the next attempt. It
// returns the error to give up with, or nil to try again.
func (r *resumeReader) failed(err error) error {
	stalled := r.connCtx != nil && errors.Is(context.Cause(r.connCtx), errStalled)
	r.Close()
	if r.ctx.Err() != nil {
		return r.ctx.Err()
	}
	var perm permanentError
	if errors.As(err, &perm) {
		return err
	}
	if r.tries++; r.tries < maxTries {
		return pause(r.ctx, r.tries)
	}
	if stalled {
		// Instead of the bare "context canceled" the stall timer produces.
		return fmt.Errorf("download stalled: no data for %s, %d times in a row (try `emx update --proxy 127.0.0.1:PORT` through another of your inbounds)", r.stallAfter, r.tries)
	}
	return fmt.Errorf("gave up after %d attempts in a row: %w", r.tries, err)
}

// Close releases the current connection, if any.
func (r *resumeReader) Close() error {
	if r.body != nil {
		r.body.Close()
		r.body = nil
	}
	if r.stall != nil {
		r.stall.Stop()
		r.cancel(nil)
	}
	return nil
}
