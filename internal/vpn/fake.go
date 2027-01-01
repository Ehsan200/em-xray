package vpn

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Fake is a simulated box for tests: an L2TP/IPsec tunnel (conn "office", LAC
// "office-l2tp"), an OpenVPN client unit and an openconnect config, with
// systemctl, ipsec and xl2tpd acted out against files under a temporary root.
type Fake struct {
	*Host
	mu      sync.Mutex
	calls   []string
	active  map[string]bool
	sa, ppp bool
	loading int // statusall calls until strongSwan knows its connections

	FailIPsec    bool // `ipsec up` fails
	DefaultRoute bool // VPNs take the default route over unless told not to
	Stubborn     bool // they take it over even then
	BadPassword  bool // the AnyConnect server refuses the login
}

// Names used by Fake.
const (
	FakeServer  = "192.0.2.1"
	FakeL2TPIP  = "10.9.0.2"
	FakeOVPNIP  = "10.8.0.2"
	FakeOCIP    = "10.7.0.2"
	FakeConfig  = "/root/vpn.config"
	fakeOwnIP   = "198.51.100.7"
	fakeOVPN    = "openvpn-client@lab.service"
	fakePPPopts = "/etc/ppp/options.office"
)

// NewFake builds the box under root; close stops its xl2tpd.
func NewFake(root string) (f *Fake, closeFn func(), err error) {
	f = &Fake{active: map[string]bool{"xl2tpd.service": true, "strongswan-starter.service": true}}
	f.Host = &Host{Root: root, StateDir: "/var/lib/emx", LookPath: func(n string) (string, error) { return "/usr/sbin/" + n, nil }, Run: f.run, Addr: f.addr, Source: f.source}
	for p, text := range map[string]string{
		"/etc/ipsec.conf": "config setup\n    uniqueids = yes\nconn office\n    type=transport   # L2TP\n" +
			"    right=" + FakeServer + "      # vpn.example.com\n    rightprotoport=17/1701\nconn other\n    right=192.0.2.99\n",
		"/etc/xl2tpd/xl2tpd.conf": "[global]\nport = 1701\n; [lac old]\n[lac office-l2tp]\nlns = " + FakeServer +
			"\npppoptfile = " + fakePPPopts + "\nautodial = yes\n",
		fakePPPopts:                    "noauth\nmtu 1400\n",
		"/etc/openvpn/client/lab.conf": "client\ndev tun\n",
		FakeConfig:                     "server=vpn.example.com\nuser=me\n",
		"/proc/81/fdinfo/5":            "iff:\toc-cisco\n",
		// Another pppd, with its own options file and server.
		"/run/ppp0.pid":     "70\n",
		"/proc/70/cmdline":  "/usr/sbin/pppd\x00file\x00/etc/ppp/options.dsl\x00ipparam\x00192.0.2.50\x00",
		"/proc/80/fdinfo/5": "pos:\t0\nflags:\t0104002\niff:\ttun3\n",
	} {
		if err := f.write(p, text); err != nil {
			return nil, nil, err
		}
	}
	pipe := f.path("/run/xl2tpd/l2tp-control")
	if err := os.MkdirAll(filepath.Dir(pipe), 0o755); err != nil {
		return nil, nil, err
	}
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		return nil, nil, err
	}
	// Read-write, so the pipe stays open between writers.
	rd, err := os.OpenFile(pipe, os.O_RDWR, 0)
	if err != nil {
		return nil, nil, err
	}
	go func() {
		for sc := bufio.NewScanner(rd); sc.Scan(); {
			f.xl2tpd(sc.Text())
		}
	}()
	return f, func() { rd.Close() }, nil
}

func (f *Fake) write(p, text string) error {
	full := f.path(p)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return err
	}
	return os.WriteFile(full, []byte(text), 0o644)
}

func (f *Fake) xl2tpd(cmd string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "xl2tpd "+cmd)
	switch cmd {
	case "c office-l2tp":
		f.dialLocked()
	case "d office-l2tp":
		f.ppp = false
		os.Remove(f.path("/run/ppp1.pid"))
	}
}

func (f *Fake) dialLocked() {
	if !f.sa {
		return // the server ignores L2TP outside IPsec
	}
	f.ppp = true
	_ = f.write("/proc/71/cmdline", "/usr/sbin/pppd\x00plugin\x00pppol2tp.so\x00pppol2tp\x007\x00passive\x00file\x00"+fakePPPopts+"\x00")
	_ = f.write("/run/ppp1.pid", "71\n")
}

// Drop breaks the L2TP tunnel the way a lost connection does.
func (f *Fake) Drop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sa, f.ppp = false, false
	os.Remove(f.path("/run/ppp1.pid"))
}

// Calls returns the commands that changed something so far, and forgets them.
func (f *Fake) Calls() []string {
	time.Sleep(50 * time.Millisecond) // the control pipe is read asynchronously
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.calls
	f.calls = nil
	return out
}

func (f *Fake) run(_ context.Context, name string, args ...string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cmd := strings.Join(append([]string{name}, args...), " ")
	last := args[len(args)-1]
	switch {
	case strings.HasPrefix(cmd, "systemctl show -p LoadState"):
		if last == "strongswan-starter.service" {
			return "LoadState=loaded\n", nil
		}
		return "LoadState=not-found\n", nil
	case strings.HasPrefix(cmd, "systemctl show -p ExecStart"):
		return "ExecStart={ path=/usr/sbin/openvpn ; argv[]=/usr/sbin/openvpn --suppress-timestamps --nobind --config lab.conf ; ignore_errors=no ; pid=0 }\n", nil
	case name == "journalctl":
		return "Started x.\nPOST https://vpn.example.com/\nUser input required in non-interactive mode\n", nil
	case strings.HasPrefix(cmd, "systemctl show"):
		if f.active[last] && strings.HasPrefix(last, "emx-vpn-") {
			return "MainPID=81\nActiveState=active\n", nil
		}
		if f.active[last] {
			return "MainPID=80\nActiveState=active\n", nil
		}
		return "MainPID=0\nActiveState=inactive\n", nil
	case strings.HasPrefix(cmd, "systemctl list-units"):
		return "openvpn.service loaded active exited OpenVPN service\n" + fakeOVPN + " loaded active running x\n", nil
	case cmd == "ipsec statusall":
		if f.loading > 0 {
			f.loading--
			return "Connections:\nSecurity Associations (0 up, 0 connecting):\n  none\n", nil
		}
		return "Connections:\n      office:  %any...192.0.2.1  IKEv1\n      office:   child:  dynamic === dynamic TRANSPORT\n", nil
	case cmd == "ipsec status office":
		if f.sa {
			return "Security Associations (1 up, 0 connecting):\n      office[1]: ESTABLISHED 1 second ago\n      office{1}:  INSTALLED, TRANSPORT, reqid 1\n", nil
		}
		return "Security Associations (0 up, 0 connecting):\n  none\n", nil
	}
	f.calls = append(f.calls, cmd)
	switch {
	case cmd == "ipsec up office":
		if f.FailIPsec || f.loading > 0 {
			return "initiating\nestablishing connection 'office' failed\n", errors.New("exit status 1")
		}
		f.sa = true
	case cmd == "ipsec down office":
		f.sa = false
	case cmd == "systemctl daemon-reload":
	case name == "systemctl":
		f.active[last] = args[0] != "stop" && !(f.BadPassword && strings.HasPrefix(last, "emx-vpn-"))
		if last == "strongswan-starter.service" {
			f.sa, f.loading = false, 2
		}
		if last == "xl2tpd.service" {
			f.ppp = false
			if f.active[last] {
				f.dialLocked() // autodial
			}
		}
	default:
		return "", fmt.Errorf("unexpected command %q", cmd)
	}
	return "", nil
}

func (f *Fake) addr(iface string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case iface == "ppp1" && f.ppp:
		return FakeL2TPIP
	case iface == "tun3" && f.active[fakeOVPN]:
		return FakeOVPNIP
	case iface == "oc-cisco" && f.active["emx-vpn-cisco.service"]:
		return FakeOCIP
	case iface == "ppp0":
		return "10.1.1.1"
	}
	return ""
}

func (f *Fake) source(string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.takes(f.ppp, fakePPPopts, "nodefaultroute") {
		return FakeL2TPIP
	}
	if f.takes(f.active[fakeOVPN], dropIn(fakeOVPN), "--route-noexec") {
		return FakeOVPNIP
	}
	return fakeOwnIP
}

// takes says whether a running VPN has the default route: it wants it, and the
// file that should hold the option against it doesn't.
func (f *Fake) takes(up bool, file, option string) bool {
	return up && (f.Stubborn || f.DefaultRoute && !strings.Contains(f.read(file), option))
}

// Read returns a file of the box.
func (f *Fake) Read(p string) string { return f.read(p) }
