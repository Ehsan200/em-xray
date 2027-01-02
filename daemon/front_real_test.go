package daemon

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	emxv1 "github.com/ehsan200/em-xray/api/emxv1"
	"github.com/ehsan200/em-xray/core/xray"
)

const frontName = "front.example.com"

// goFront is a TLS-ending proxy that passes only the given path on, like the
// user's Caddy. It fails the test when the client asks for another name.
func goFront(t *testing.T, cert xray.TLSCert, in *emxv1.InboundInfo, upTLS bool) int {
	pair, err := tls.X509KeyPair([]byte(cert.Certificate), []byte(cert.PrivateKey))
	if err != nil {
		t.Fatal(err)
	}
	scheme := "http"
	if upTLS {
		scheme = "https"
	}
	proxy := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: scheme, Host: "127.0.0.1:" + strconv.Itoa(int(in.Port))})
	proxy.Transport = &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	proxy.FlushInterval = -1
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS.ServerName != frontName || r.Host != frontName {
			t.Errorf("asked for name %q, host %q", r.TLS.ServerName, r.Host)
		}
		if !strings.HasPrefix(r.URL.Path, strings.TrimSuffix(in.Path, "/")+"/") {
			t.Errorf("path %s is not under %s", r.URL.Path, in.Path)
		}
		proxy.ServeHTTP(w, r)
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{pair}}
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(func() {
		// Not srv.Close: it waits for open requests, and a tunnel's never end.
		srv.Listener.Close()
		srv.CloseClientConnections()
	})
	return srv.Listener.Addr().(*net.TCPAddr).Port
}

// caddyFront runs a real Caddy with the block emx prints for the user.
func caddyFront(t *testing.T, bin string, cert xray.TLSCert, in *emxv1.InboundInfo) int {
	dir, port := t.TempDir(), freePort(t)
	for name, data := range map[string]string{
		"cert.pem": cert.Certificate, "key.pem": cert.PrivateKey,
		"Caddyfile": fmt.Sprintf("{\n\tadmin off\n\tauto_https off\n}\nhttps://%s:%d {\n\tbind 127.0.0.1\n\ttls %s/cert.pem %s/key.pem\n%s\n}\n",
			frontName, port, dir, dir, in.CaddyBlock),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(bin, "run", "--config", filepath.Join(dir, "Caddyfile"), "--adapter", "caddyfile")
	cmd.Env = append(os.Environ(), "XDG_DATA_HOME="+dir, "XDG_CONFIG_HOME="+dir)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	waitListening(t, port)
	return port
}

// EXTERNAL → the user's own HTTPS proxy → INTERNAL, over two real xrays, with
// users coming in by several protocols at once. The proxy is a Go one, and a
// real Caddy too when EMX_TEST_CADDY names its binary.
func TestReverseTunnelBehindOwnProxy(t *testing.T) {
	needRealXray(t)
	useFreeXrayPorts(t)
	lo, _ := ifaceNames(t)
	if lo == "" {
		t.Skip("no loopback interface")
	}
	ctx := context.Background()
	target := "http://" + startHTTP204(t) + "/generate_204"
	cert, err := xray.NewSelfSignedTLS(frontName)
	if err != nil {
		t.Fatal(err)
	}
	caddy := os.Getenv("EMX_TEST_CADDY")
	for _, template := range []string{xray.TunnelProxy, xray.TunnelTLS} {
		for _, kind := range []string{"go", "caddy"} {
			t.Run(template+"/"+kind, func(t *testing.T) {
				if kind == "caddy" && caddy == "" {
					t.Skip("EMX_TEST_CADDY not set")
				}
				internal, external := newRevSide(t), newRevSide(t)
				tun, err := internal.use().InboundAdd(ctx, &emxv1.InboundAddRequest{
					Name: "tun", Template: template, Target: "tunnel", PublicHost: "127.0.0.1", Port: int32(freePort(t)),
					Path: "/api", Front: &emxv1.Front{Host: frontName, Addr: "127.0.0.1"},
				})
				if err != nil {
					t.Fatal(err)
				}
				var ports []int
				for _, tmpl := range []string{"socks", "socks-public"} {
					p := freePort(t)
					if _, err := internal.srv.InboundAdd(ctx, &emxv1.InboundAddRequest{Name: tmpl, Template: tmpl, Target: "reverse:tun", Port: int32(p)}); err != nil {
						t.Fatal(err)
					}
					ports = append(ports, p)
				}
				if _, err := internal.srv.InboundAdd(ctx, &emxv1.InboundAddRequest{Name: "dup", Template: "vless-tls", Target: "reverse:tun", Port: int32(ports[0])}); err == nil {
					t.Error("accepted a port another inbound has")
				}
				internal.up()
				waitListening(t, int(tun.Inbound.Port))

				var port int
				if kind == "caddy" {
					port = caddyFront(t, caddy, cert, tun.Inbound)
				} else {
					port = goFront(t, cert, tun.Inbound, template == xray.TunnelTLS)
				}
				// The port is known only now: this is `emx in front` on a live tunnel.
				r, err := internal.use().InboundSetFront(ctx, &emxv1.InboundFrontRequest{Id: tun.Inbound.Id,
					Front: &emxv1.Front{Host: frontName, Addr: "127.0.0.1", Port: int32(port)}})
				if err != nil {
					t.Fatal(err)
				}
				// A real front has a public certificate; this one is pinned instead.
				link := strings.Replace(r.Inbound.ShareLink, "#", "&pcs="+xray.CertSHA256(cert.Certificate)+"#", 1)
				if _, err := external.use().EntryAdd(ctx, &emxv1.EntryAddRequest{Name: "tun", Link: link, Reverse: "iface:" + lo}); err != nil {
					t.Fatal(err)
				}
				// Keeps the external xray running on its own.
				if _, err := external.srv.InboundAdd(ctx, &emxv1.InboundAddRequest{Name: "other", Template: "socks", Target: "direct", Port: int32(freePort(t))}); err != nil {
					t.Fatal(err)
				}
				external.up()
				eventually(t, "socks through the tunnel", func() error {
					return fetchVia("socks5://127.0.0.1:"+strconv.Itoa(ports[0]), target)
				})
				pub, err := internal.store.GetInboundByName("socks-public")
				if err != nil {
					t.Fatal(err)
				}
				if err := fetchVia(fmt.Sprintf("http://%s:%s@127.0.0.1:%d", pub.SocksUser, pub.Password, ports[1]), target); err != nil {
					t.Errorf("second way in: %v", err)
				}
				// Longer than a proxy's buffers: the connection must stay open.
				time.Sleep(3 * time.Second)
				internal.use()
				if r, err := internal.srv.TunnelTest(ctx, &emxv1.TunnelTestRequest{Id: tun.Inbound.Id, Url: target}); err != nil || r.Error != "" {
					t.Errorf("tunnel test: %v %v", r, err)
				}
			})
		}
	}
}
