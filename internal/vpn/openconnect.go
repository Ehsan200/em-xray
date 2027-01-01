package vpn

import (
	"context"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Cisco AnyConnect (and the other protocols openconnect speaks) has no service
// of its own, so emx writes a systemd unit per VPN around the user's
// openconnect config file. In its own unit it outlives a restart of emx.

// KindOpenConnect is a VPN run from an openconnect config file.
const KindOpenConnect = "openconnect"

// configRe is a path that needs no escaping in a unit file.
var configRe = regexp.MustCompile(`^/[A-Za-z0-9_./@+ -]+$`)

// OpenConnect describes the VPN called name that runs from config.
func OpenConnect(name, config string) Tunnel {
	return Tunnel{Kind: KindOpenConnect, Unit: "emx-vpn-" + unitSafe(name) + ".service", Config: config}
}

var unsafeRe = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

// unitSafe maps a VPN name to what unit and interface names allow, keeping
// names that had to be changed apart.
func unitSafe(name string) string {
	s := unsafeRe.ReplaceAllString(name, "-")
	if s != name {
		s += fmt.Sprintf("-%04x", crc32.ChecksumIEEE([]byte(name))&0xffff)
	}
	return s
}

// ifaceName is the interface an openconnect VPN gets. Linux allows 15 bytes.
func (t Tunnel) ifaceName() string {
	n := strings.TrimSuffix(strings.TrimPrefix(t.Unit, "emx-vpn-"), ".service")
	if len(n) > 12 {
		n = fmt.Sprintf("%s-%04x", n[:7], crc32.ChecksumIEEE([]byte(n))&0xffff)
	}
	return "oc-" + n
}

// CheckOpenConnect reports why a config can't be used.
func (h *Host) CheckOpenConnect(config string) error {
	if !configRe.MatchString(config) || filepath.Clean(config) != config {
		return fmt.Errorf("%q: want the full path of an openconnect config file, without special characters", config)
	}
	st, err := os.Stat(h.path(config))
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("%s is not a file", config)
	}
	if _, err := h.LookPath("openconnect"); err != nil {
		return fmt.Errorf("openconnect is not installed on this server")
	}
	return nil
}

func (h *Host) passwordFile(t Tunnel) string {
	return filepath.Join(h.StateDir, "vpn", strings.TrimSuffix(t.Unit, ".service")+".password")
}

// SetPassword stores the password openconnect is given on its standard input,
// readable by root only. An empty one removes it.
func (h *Host) SetPassword(t Tunnel, password string) error {
	if strings.ContainsAny(password, "\r\n") {
		return fmt.Errorf("the password must be a single line")
	}
	f := h.path(h.passwordFile(t))
	if password == "" {
		if err := os.Remove(f); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(f), 0o700); err != nil {
		return err
	}
	_ = os.Remove(f) // so an existing file's wider mode can't linger
	return os.WriteFile(f, []byte(password+"\n"), 0o600)
}

// ifaceScript replaces openconnect's vpnc-script, which would install the
// routes and DNS servers the VPN pushes.
const ifaceScript = `#!/bin/sh
# Written by emx: give the VPN interface its address and nothing else, so the
# routes and DNS of this server stay as they are.
set -e
case "$reason" in
connect)
	ip link set dev "$TUNDEV" up mtu "${INTERNAL_IP4_MTU:-1400}"
	if [ -n "$INTERNAL_IP4_ADDRESS" ]; then
		ip -4 addr replace "$INTERNAL_IP4_ADDRESS/32" dev "$TUNDEV"
	fi
	;;
esac
`

func (h *Host) writeOpenConnectUnit(ctx context.Context, t Tunnel) error {
	if err := h.CheckOpenConnect(t.Config); err != nil {
		return fatalf("%v", err)
	}
	bin, _ := h.LookPath("openconnect")
	script := filepath.Join(h.StateDir, "vpn", "iface-only.sh")
	if _, err := h.writeNew(script, ifaceScript, 0o755); err != nil {
		return err
	}
	// The config comes first: options after it win over what it says.
	args := []string{bin, quote("--config=" + t.Config), quote("--script=/bin/sh " + script), "--interface=" + t.ifaceName(), "--non-inter"}
	stdin := "null"
	if _, err := os.Stat(h.path(h.passwordFile(t))); err == nil {
		args = append(args, "--passwd-on-stdin")
		stdin = "file:" + h.passwordFile(t)
	}
	kind := "simple"
	for _, line := range strings.Split(h.read(t.Config), "\n") {
		if strings.TrimSpace(line) == "background" {
			kind = "forking"
		}
	}
	// No Restart=: emx reconnects, with a growing delay, so a refused login
	// isn't repeated until the account is locked. SIGINT makes openconnect log
	// out, which frees the session on the server.
	changed, err := h.writeNew(unitDir+"/"+t.Unit, fmt.Sprintf(`# Written by emx (emx vpn).
[Unit]
Description=emx VPN from %s
After=network-online.target

[Service]
Type=%s
WorkingDirectory=%s
ExecStart=%s
StandardInput=%s
KillSignal=SIGINT
TimeoutStopSec=10
`, t.Config, kind, filepath.Dir(t.Config), strings.Join(args, " "), stdin), 0o644)
	if err != nil || !changed {
		return err
	}
	return h.reloadUnits(ctx)
}

func quote(s string) string { return `"` + s + `"` }

// unitFailure explains why a unit stopped, from the end of its log.
func (h *Host) unitFailure(ctx context.Context, t Tunnel) error {
	out, _ := h.run(ctx, queryTimeout, "journalctl", "-u", t.Unit, "-n", "12", "-o", "cat", "--no-pager")
	var lines []string
	for _, l := range strings.Split(out, "\n") {
		l = strings.TrimSpace(l)
		// systemd's own lines say that it failed, not why.
		if l == "" || strings.Contains(l, t.Unit) || strings.HasPrefix(l, "Started ") || strings.HasPrefix(l, "-- ") {
			continue
		}
		lines = append(lines, l)
	}
	why := strings.Join(lines[max(0, len(lines)-3):], "; ")
	if t.Kind == KindOpenConnect {
		for _, s := range []string{"Login failed", "User input required", "Authentication failed"} {
			if strings.Contains(out, s) {
				return fatalf("the VPN server refused the login or asked for something more (%s); set the password with `emx vpn password`", why)
			}
		}
	}
	if why == "" {
		why = "no output"
	}
	return fmt.Errorf("%s stopped: %s", t.Unit, why)
}
