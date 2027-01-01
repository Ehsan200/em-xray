package vpn

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// A VPN normally installs routes, often a default route that pulls the whole
// server into the tunnel. emx wants only the interface: inbounds are bound to
// it, which needs no route. So each kind of tunnel is told not to add any:
//
//	l2tp         nodefaultroute, appended to the LAC's pppd options file
//	openvpn      --route-noexec, in a systemd drop-in for the client's unit
//	openconnect  a network script of our own that only sets the address
//
// The first two change files the user owns, in one recognizable place each,
// and Release puts them back.

const (
	unitDir = "/etc/systemd/system"
	pppLine = "nodefaultroute # added by emx: keep the server's default route"
)

// isolate makes sure the tunnel won't touch the server's routes when it is
// next started.
func (h *Host) isolate(ctx context.Context, t Tunnel) error {
	switch t.Kind {
	case KindL2TP:
		return h.isolateL2TP(t)
	case KindOpenVPN:
		return h.isolateOpenVPN(ctx, t)
	default:
		return h.writeOpenConnectUnit(ctx, t)
	}
}

// Release undoes isolate, for a VPN emx no longer controls.
func (h *Host) Release(ctx context.Context, t Tunnel) error {
	switch t.Kind {
	case KindL2TP:
		lac, _ := h.lac(t.LAC)
		f := lac["pppoptfile"]
		text := h.read(f)
		if f == "" || !strings.Contains(text, pppLine+"\n") {
			return nil
		}
		return h.rewrite(f, strings.ReplaceAll(text, pppLine+"\n", ""))
	case KindOpenVPN:
		d := h.path(dropIn(t.Unit))
		if err := os.Remove(d); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		_ = os.Remove(filepath.Dir(d)) // only if empty
	default:
		for _, f := range []string{unitDir + "/" + t.Unit, h.passwordFile(t)} {
			if err := os.Remove(h.path(f)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
	}
	return h.reloadUnits(ctx)
}

func (h *Host) reloadUnits(ctx context.Context) error {
	_, err := h.run(ctx, startTimeout, "systemctl", "daemon-reload")
	return err
}

// rewrite replaces a file's content, keeping its owner and mode: it may hold
// secrets, and a half-written one would break the VPN.
func (h *Host) rewrite(p, text string) error {
	full, err := filepath.EvalSymlinks(h.path(p))
	if err != nil {
		return err
	}
	st, err := os.Stat(full)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(full), ".emx-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.WriteString(text)
	if err = errors.Join(err, tmp.Chmod(st.Mode().Perm()), chownLike(tmp, st), tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), full)
}

// writeNew writes a file of emx's own, reporting whether it changed.
func (h *Host) writeNew(p, text string, mode os.FileMode) (bool, error) {
	full := h.path(p)
	if old, err := os.ReadFile(full); err == nil && string(old) == text {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return false, err
	}
	if err := os.WriteFile(full, []byte(text), mode); err != nil {
		return false, err
	}
	return true, os.Chmod(full, mode)
}

func (h *Host) isolateL2TP(t Tunnel) error {
	lac, ok := h.lac(t.LAC)
	if !ok {
		return fatalf("no [lac %s] in %s", t.LAC, xl2tpdConf)
	}
	f := lac["pppoptfile"]
	if f == "" {
		// Nowhere to put the option. pppd adds no default route unless asked,
		// and the check after connecting catches the rest.
		return nil
	}
	b, err := os.ReadFile(h.path(f))
	if err != nil {
		return fatalf("pppd options file of [lac %s]: %v", t.LAC, err)
	}
	// The last of defaultroute / nodefaultroute wins.
	last := ""
	for _, line := range strings.Split(string(b), "\n") {
		if w := strings.Fields(line); len(w) > 0 && slices.Contains([]string{"defaultroute", "nodefaultroute", "-defaultroute"}, w[0]) {
			last = w[0]
		}
	}
	if last == "nodefaultroute" || last == "-defaultroute" {
		return nil
	}
	text := strings.ReplaceAll(string(b), pppLine+"\n", "")
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	return h.rewrite(f, text+pppLine+"\n")
}

func dropIn(unit string) string { return unitDir + "/" + unit + ".d/emx-no-routes.conf" }

var (
	argvRe = regexp.MustCompile(`argv\[\]=(.*?) ; `)
	// plainArgsRe is a command line that means the same in a unit file as it
	// does here: no quoting, variables or specifiers.
	plainArgsRe = regexp.MustCompile(`^/[A-Za-z0-9_./=:,@+ -]+$`)
)

func (h *Host) isolateOpenVPN(ctx context.Context, t Tunnel) error {
	conf, ok := h.openvpnConf(t.Unit)
	if !ok || isOpenVPNServer(conf) {
		// A server's routes lead to its own clients. An unknown config is
		// left to the check after connecting.
		return nil
	}
	out, err := h.run(ctx, queryTimeout, "systemctl", "show", "-p", "ExecStart", t.Unit)
	if err != nil {
		return err
	}
	m := argvRe.FindStringSubmatch(out)
	if m == nil {
		return fatalf("no such unit: %s", t.Unit)
	}
	if strings.Contains(m[1]+" ", " --route-noexec ") {
		return nil
	}
	if !plainArgsRe.MatchString(m[1]) {
		return fatalf("can't adapt the command line of %s; add route-noexec to its config instead", t.Unit)
	}
	changed, err := h.writeNew(dropIn(t.Unit), "# Written by emx: the VPN gets an interface but adds no routes to this server.\n"+
		"[Service]\nExecStart=\nExecStart="+m[1]+" --route-noexec\n", 0o644)
	if err != nil || !changed {
		return err
	}
	return h.reloadUnits(ctx)
}

// openvpnConf returns the config text behind a packaged OpenVPN unit.
func (h *Host) openvpnConf(unit string) (string, bool) {
	tmpl, inst, ok := strings.Cut(strings.TrimSuffix(unit, ".service"), "@")
	if !ok {
		return "", false
	}
	for _, d := range openvpnDirs {
		if d.unit == tmpl {
			b, err := os.ReadFile(h.path(d.dir + "/" + inst + ".conf"))
			return string(b), err == nil
		}
	}
	return "", false
}

func isOpenVPNServer(conf string) bool {
	for _, line := range strings.Split(conf, "\n") {
		if f := strings.Fields(line); len(f) > 1 && (f[0] == "server" || f[0] == "server-bridge" || f[0] == "mode" && f[1] == "server") {
			return true
		}
	}
	return false
}

// LooseReversePath lets replies in on the tunnel. With strict filtering the
// kernel drops packets arriving on an interface it has no route out of.
func (h *Host) LooseReversePath(iface string) error {
	const dir = "/proc/sys/net/ipv4/conf/"
	// The higher of the two values applies: 0 off, 1 strict, 2 loose.
	all, own := strings.TrimSpace(h.read(dir+"all/rp_filter")), strings.TrimSpace(h.read(dir+iface+"/rp_filter"))
	if max(all, own) != "1" {
		return nil
	}
	if err := os.WriteFile(h.path(dir+iface+"/rp_filter"), []byte("2"), 0o644); err != nil {
		return fmt.Errorf("allow replies on %s: %w", iface, err)
	}
	return nil
}
