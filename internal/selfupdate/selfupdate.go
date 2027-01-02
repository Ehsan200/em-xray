// Package selfupdate checks GitHub releases for a newer emx and replaces the
// running binary in place.
package selfupdate

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Repo is the GitHub owner/name releases are pulled from.
const Repo = "Ehsan200/em-xray"

const maxDownload = 128 << 20 // 128 MiB safety cap for a release asset

// Transport tunables. Deliberately NO http.Client.Timeout: that caps the whole
// exchange including the body, which turns a slow-but-healthy download of a
// ~30 MiB release tarball into a hard failure on a throttled link. Liveness is
// enforced by stallTimeout instead — bytes must keep arriving, but they may
// take as long as they take.
const (
	dialTimeout    = 15 * time.Second
	tlsTimeout     = 20 * time.Second
	headerTimeout  = 45 * time.Second
	stallTimeout   = 30 * time.Second // no bytes for this long → reconnect and resume
	metaHTTPTimout = 20 * time.Second // cap for one attempt at the small JSON call
	metaBudget     = 45 * time.Second // cap for all attempts at it together
)

// NewClient builds the HTTP client update traffic uses.
//
// proxy is an explicit proxy URL (`socks5h://host:port`, `http://host:port`);
// empty falls back to the HTTPS_PROXY/HTTP_PROXY environment. A bare
// `host:port` is read as socks5h, since that is what an emx socks inbound
// speaks.
//
// user/pass authenticate to that proxy. Credentials may also be written inline
// (`socks5h://user:pass@host:port`), but the separate arguments are the
// reliable form: they are escaped here, so a password containing `@`, `:` or
// `/` needs no hand-encoding. When given, they override any inline userinfo —
// including on a proxy that came from the environment.
func NewClient(proxy, user, pass string) (*http.Client, error) {
	tr, err := newTransport(proxy, user, pass)
	if err != nil {
		return nil, err
	}
	return &http.Client{Transport: tr}, nil
}

func newTransport(proxy, user, pass string) (*http.Transport, error) {
	tr := &http.Transport{
		TLSHandshakeTimeout:   tlsTimeout,
		ResponseHeaderTimeout: headerTimeout,
		ForceAttemptHTTP2:     true,
	}
	tr.DialContext = (&net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}).DialContext

	pick := http.ProxyFromEnvironment
	if proxy = strings.TrimSpace(proxy); proxy != "" {
		u, err := parseProxyURL(proxy)
		if err != nil {
			return nil, err
		}
		pick = http.ProxyURL(u)
	}
	if user != "" || pass != "" {
		pick = withCredentials(pick, user, pass)
	}
	tr.Proxy = pick
	return tr, nil
}

// proxySchemes are the schemes net/http can actually dial a proxy over.
var proxySchemes = map[string]bool{"http": true, "https": true, "socks5": true, "socks5h": true}

// parseProxyURL turns the --proxy argument into a URL, defaulting a bare
// host:port to socks5h (an emx socks inbound). socks5h keeps DNS on the proxy
// side, which is the point of tunnelling the update in the first place.
func parseProxyURL(proxy string) (*url.URL, error) {
	if !strings.Contains(proxy, "://") {
		proxy = "socks5h://" + proxy
	}
	u, err := url.Parse(proxy)
	if err != nil {
		return nil, fmt.Errorf("bad proxy %q: %w", proxy, err)
	}
	if !proxySchemes[u.Scheme] {
		return nil, fmt.Errorf("unsupported proxy scheme %q (want http, https, socks5 or socks5h)", u.Scheme)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("proxy %q has no host:port", proxy)
	}
	return u, nil
}

// withCredentials wraps a proxy picker so the chosen URL carries user/pass.
// net/http reads these for both proxy kinds: socks5 username/password auth, and
// a Proxy-Authorization header for http(s).
func withCredentials(next func(*http.Request) (*url.URL, error), user, pass string) func(*http.Request) (*url.URL, error) {
	return func(r *http.Request) (*url.URL, error) {
		u, err := next(r)
		if err != nil || u == nil {
			return u, err
		}
		withUser := *u
		withUser.User = url.UserPassword(user, pass)
		return &withUser, nil
	}
}

// client returns c, or a default one when the caller passed nil.
func client(c *http.Client) *http.Client {
	if c != nil {
		return c
	}
	d, err := NewClient("", "", "")
	if err != nil {
		return http.DefaultClient
	}
	return d
}

// Release is the subset of a GitHub release we use.
type Release struct {
	Tag    string
	Assets []Asset
}

// Asset is one downloadable file on a release.
type Asset struct {
	Name string
	URL  string
}

// Latest fetches the latest published release for the repo, retrying a dropped
// connection. This is a small JSON call, so it carries its own short cap
// regardless of the caller's ctx — checking for an update must never be what
// makes a command hang.
func Latest(ctx context.Context, c *http.Client) (*Release, error) {
	return latest(ctx, c, latestURL)
}

const latestURL = "https://api.github.com/repos/" + Repo + "/releases/latest"

func latest(ctx context.Context, c *http.Client, endpoint string) (*Release, error) {
	ctx, cancel := context.WithTimeout(ctx, metaBudget)
	defer cancel()
	for tries := 1; ; tries++ {
		rel, err := fetchRelease(ctx, c, endpoint)
		var perm permanentError
		if err == nil || errors.As(err, &perm) || tries == maxTries || pause(ctx, tries) != nil {
			return rel, err
		}
	}
}

func fetchRelease(ctx context.Context, c *http.Client, endpoint string) (*Release, error) {
	ctx, cancel := context.WithTimeout(ctx, metaHTTPTimout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := client(c).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, statusErr("github releases", resp)
	}
	var raw struct {
		TagName string `json:"tag_name"`
		Assets  []struct {
			Name string `json:"name"`
			URL  string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&raw); err != nil {
		return nil, err
	}
	rel := &Release{Tag: raw.TagName}
	for _, a := range raw.Assets {
		rel.Assets = append(rel.Assets, Asset{Name: a.Name, URL: a.URL})
	}
	return rel, nil
}

// AssetURL returns the download URL of the tarball matching goos/goarch.
func (r *Release) AssetURL(goos, goarch string) (string, bool) {
	suffix := fmt.Sprintf("-%s-%s.tar.gz", goos, goarch)
	for _, a := range r.Assets {
		if strings.HasSuffix(a.Name, suffix) {
			return a.URL, true
		}
	}
	return "", false
}

// Newer reports whether latest is a newer version than current. A non-release
// current ("dev"/empty) is always considered outdated. Tags are vMAJOR.MINOR.PATCH.
func Newer(current, latest string) bool {
	cur, okc := parseVer(current)
	lat, okl := parseVer(latest)
	if !okl {
		return false // can't understand the remote tag → don't offer an update
	}
	if !okc {
		return true // dev build → any real release is "newer"
	}
	for i := 0; i < 3; i++ {
		if lat[i] != cur[i] {
			return lat[i] > cur[i]
		}
	}
	return false
}

func parseVer(v string) ([3]int, bool) {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v = v[:i] // drop prerelease/build metadata
	}
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return [3]int{}, false
	}
	var out [3]int
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return [3]int{}, false
		}
		out[i] = n
	}
	return out, true
}

// Apply downloads the tarball at url, extracts the emx binary, and atomically
// replaces the currently-running executable with it. The caller should restart
// any long-running process (the daemon) afterwards. progress, if non-nil, is
// called as bytes arrive; total is -1 when the server sends no Content-Length.
func Apply(ctx context.Context, c *http.Client, url string, progress func(done, total int64)) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	// Stream the binary straight into a temp file beside the executable, then
	// rename it over: holding ~90 MB in memory got the updater OOM-killed on
	// small VPSes already running the daemon and xray.
	dir := filepath.Dir(exe)
	tmp, err := os.CreateTemp(dir, ".emx-update-*")
	if err != nil {
		return fmt.Errorf("cannot write to %s (need write permission): %w", dir, err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op after a successful rename
	if err := download(ctx, c, url, progress, stallTimeout, tmp); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0o755); err != nil {
		return err
	}
	return os.Rename(tmpName, exe)
}

// download fetches the .tar.gz at url and writes its `emx` entry to dst,
// streaming — nothing is held in memory.
//
// The release tarball is tens of megabytes, and the boxes emx runs on are
// exactly the ones with slow, shaped or unstable links. So the transfer is
// bounded by PROGRESS, not by a stopwatch: a download creeping along at
// 50 KiB/s finishes, and one whose connection drops or goes silent for
// stallAfter carries on from there on a new connection (see resumeReader).
func download(ctx context.Context, c *http.Client, url string, progress func(done, total int64), stallAfter time.Duration, dst io.Writer) error {
	src := &resumeReader{ctx: ctx, client: client(c), url: url, stallAfter: stallAfter, report: progress, total: -1}
	defer src.Close()
	return extract(io.LimitReader(src, maxDownload), dst)
}

// extract writes the `emx` entry of a release .tar.gz to dst.
func extract(src io.Reader, dst io.Writer) error {
	gz, err := gzip.NewReader(src)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return fmt.Errorf("archive has no emx binary")
		}
		if err != nil {
			return err
		}
		if h.Typeflag == tar.TypeReg && filepath.Base(h.Name) == "emx" {
			if _, err := io.Copy(dst, io.LimitReader(tr, maxDownload)); err != nil {
				return err
			}
			// The checksum sits at the very end; read up to it, so a damaged
			// download is never installed.
			if _, err := io.Copy(io.Discard, gz); err != nil {
				return fmt.Errorf("check the archive: %w", err)
			}
			return nil
		}
	}
}

// Stage copies the emx build in src, a binary or a release .tar.gz, to an
// executable temp file beside target, ready to be renamed over it.
func Stage(src, target string) (string, error) {
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer in.Close()
	dir := filepath.Dir(target)
	tmp, err := os.CreateTemp(dir, ".emx-update-*")
	if err != nil {
		return "", fmt.Errorf("cannot write to %s (run it with sudo): %w", dir, err)
	}
	r := bufio.NewReader(in)
	if magic, _ := r.Peek(2); len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		err = extract(r, tmp)
	} else {
		_, err = io.Copy(tmp, r)
	}
	if err == nil {
		err = tmp.Chmod(0o755)
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp.Name())
		return "", fmt.Errorf("read %s: %w", src, err)
	}
	return tmp.Name(), nil
}
