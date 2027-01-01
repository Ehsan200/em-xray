package vpn

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

const (
	queryTimeout = 10 * time.Second
	startTimeout = 60 * time.Second
	linkTimeout  = 30 * time.Second // for the interface to get an address
)

// Host is the box the tunnels live on. Tests replace its parts.
type Host struct {
	Root     string // prefix of every file path; "" on a real box
	StateDir string // where emx keeps its own files
	// LookPath finds an installed program.
	LookPath func(name string) (string, error)
	// Run runs a command and returns its combined output.
	Run func(ctx context.Context, name string, args ...string) (string, error)
	// Addr returns an interface's IPv4 address, "" when it is missing or down.
	Addr func(iface string) string
	// Source returns the local address packets to dst would leave from.
	Source func(dst string) string
	// Settle is how long routes get to appear after an interface comes up.
	Settle time.Duration
}

// NewHost returns the real box, with emx's own files under stateDir.
func NewHost(stateDir string) *Host {
	return &Host{
		StateDir: stateDir,
		LookPath: exec.LookPath,
		Run: func(ctx context.Context, name string, args ...string) (string, error) {
			cmd := exec.CommandContext(ctx, name, args...)
			// A child that outlives its killed parent can hold the output
			// pipe open; don't wait for it.
			cmd.WaitDelay = time.Second
			cmd.Env = append(os.Environ(), "LC_ALL=C")
			out, err := cmd.CombinedOutput()
			return string(out), err
		},
		Addr:   IfaceIPv4,
		Source: sourceFor,
		Settle: 2 * time.Second,
	}
}

func (h *Host) run(ctx context.Context, d time.Duration, name string, args ...string) (string, error) {
	rctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	out, err := h.Run(rctx, name, args...)
	if err == nil {
		return out, nil
	}
	if ctx.Err() == nil && rctx.Err() != nil {
		err = fmt.Errorf("no answer within %s", d)
	}
	what := strings.Join(append([]string{name}, args...), " ")
	if last := lastLine(out); last != "" {
		return out, fmt.Errorf("%s: %w: %s", what, err, last)
	}
	return out, fmt.Errorf("%s: %w", what, err)
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// IfaceIPv4 returns an interface's first IPv4 address, "" when the interface
// is missing, down or has none.
func IfaceIPv4(name string) string {
	ifc, err := net.InterfaceByName(name)
	if err != nil || ifc.Flags&net.FlagUp == 0 {
		return ""
	}
	addrs, _ := ifc.Addrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil {
			return n.IP.String()
		}
	}
	return ""
}

// sourceFor asks the kernel's routing; connecting a UDP socket sends nothing.
func sourceFor(dst string) string {
	c, err := net.Dial("udp4", net.JoinHostPort(dst, "9"))
	if err != nil {
		return ""
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).IP.String()
}

// pppIface finds the interface of the pppd that xl2tpd started for a LAC.
// pppd records its pid per interface; its arguments hold the LAC's options file
// and, in some xl2tpd builds, the server's address as ipparam. Two links that
// can't be told apart match nothing: traffic must not enter the wrong tunnel.
func (h *Host) pppIface(lac map[string]string) (found string) {
	files, _ := filepath.Glob(h.path("/run/ppp*.pid"))
	newer, _ := filepath.Glob(h.path("/run/pppd/ppp*.pid")) // pppd 2.5+
	files = append(files, newer...)
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		args := strings.Split(h.read("/proc/"+strings.TrimSpace(string(b))+"/cmdline"), "\x00")
		if len(args) == 0 || !strings.Contains(filepath.Base(args[0]), "pppd") {
			continue // stale pid file
		}
		if !slices.Contains(args, "pppol2tp") && !slices.Contains(args, "pppol2tp.so") && argAfter(args, "ipparam") == "" {
			continue // not started by xl2tpd
		}
		if argAfter(args, "file") != lac["pppoptfile"] {
			continue
		}
		// A hostname LNS shows up resolved, so only an address can be compared.
		peer, got := lnsHost(lac), argAfter(args, "ipparam")
		if got != "" && net.ParseIP(peer) != nil && got != peer {
			continue
		}
		iface := strings.TrimSuffix(filepath.Base(f), ".pid")
		if found != "" && found != iface {
			return ""
		}
		found = iface
	}
	return found
}

func argAfter(args []string, key string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == key {
			return args[i+1]
		}
	}
	return ""
}

// tunIface returns the tun/tap interface a process holds open.
func (h *Host) tunIface(pid string) string {
	files, _ := filepath.Glob(h.path("/proc/" + pid + "/fdinfo/*"))
	for _, f := range files {
		b, _ := os.ReadFile(f)
		for _, line := range strings.Split(string(b), "\n") {
			if v, ok := strings.CutPrefix(line, "iff:"); ok {
				return strings.TrimSpace(v)
			}
		}
	}
	return ""
}

// lacCommand writes to xl2tpd's control pipe. Opening it without O_NONBLOCK
// would hang for as long as nothing reads it.
func (h *Host) lacCommand(cmd string) error {
	f, err := os.OpenFile(h.path("/run/xl2tpd/l2tp-control"), os.O_WRONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ENXIO) || errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("xl2tpd is not listening on its control pipe")
		}
		return err
	}
	_, err = f.WriteString(cmd + "\n")
	return errors.Join(err, f.Close())
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
