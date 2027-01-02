# em-xray

Single-binary Linux daemon + CLI wrapping [xray-core](https://github.com/XTLS/Xray-core).

Two jobs:

1. **Master dialer** — a subscription URL becomes a live pool of nodes; a "master" outbound tunnels
   through whichever node is currently fastest, with **no xray restart** when the pool changes.
2. **Server** — expose `vless` / `vmess` / `trojan` / `hysteria2` / `socks` listeners (keys, TLS certs,
   share link + QR auto-generated), egressing through a master, with per-user accounts and quotas.

```
your client ──vless/reality──▶ emx inbound ──▶ master ──dialerProxy──▶ fastest node ──▶ internet
                                              (best 2 + hot spare, burst observatory)
```

The xray binary and geo data are embedded. Interactive menus: run any command group bare (`emx`,
`emx in`, `emx sub`, `emx entry`).

---

## Install

Prebuilt linux/macOS × amd64/arm64 archives are attached to each release.

```bash
case "$(uname -m)" in
  x86_64|amd64) ARCH=amd64 ;;
  aarch64|arm64) ARCH=arm64 ;;
  *) echo "unsupported: $(uname -m)"; exit 1 ;;
esac
LATEST_URL="$(curl -fsSLI -o /dev/null -w '%{url_effective}' https://github.com/Ehsan200/em-xray/releases/latest)"
VERSION="${LATEST_URL##*/}"
DIR="$(mktemp -d)"
curl -fL "https://github.com/Ehsan200/em-xray/releases/download/${VERSION}/emx-${VERSION}-linux-${ARCH}.tar.gz" -o "$DIR/emx.tar.gz"
tar -xzf "$DIR/emx.tar.gz" -C "$DIR"
sudo install -m 0755 "$DIR/emx-linux-${ARCH}/emx" /usr/local/bin/emx
rm -rf "$DIR"
emx version
```

Then run it as a root system service (required if emx manages Caddy):

```bash
sudo emx systemd install --system --now
sudo emx status
sudo emx                      # interactive menu
```

**One machine, one database.** Root uses `/root/.local/share/emx/emx.db` and `/tmp/emx-0`, ignoring
any `HOME` / XDG / `TMPDIR` that sudo passes through, so `sudo emx` and the system service are always
the same instance. Once root state exists, a plain `emx` refuses to open a second, private scope:

```
this machine's emx state belongs to root (/tmp/emx-0); run `sudo emx ...` so both use the same
database, or set EMX_USER_SCOPE=1 to keep a separate per-user daemon
```

Build from source instead (needs Go and the xray assets):

```bash
make fetch-xray TARGET=linux-amd64     # linux-amd64 | linux-arm64 | darwin-amd64 | darwin-arm64
make build                             # ./emx
```

---

## Quick start

```bash
sudo emx start                                  # only if you skipped the systemd unit

sudo emx sub add mysub "https://provider/link"  # 1. node pool
sudo emx entry add mymaster \
    --link "vless://…your-server…" \
    --dialer "xraysub:mysub"                    # 2. master dialing through the pool
sudo emx in add gate --to master:mymaster       # 3. listener for your devices → prints vless://…

sudo emx in qr 1                                # link as a QR code
sudo emx winner                                 # nodes each master currently spreads over
sudo emx health                                 # per-node health timeline of every pool
sudo emx traffic                                # per-inbound/outbound charts
sudo emx speed                                  # live ↑/↓ throughput
```

Extra client accounts on one listener, each with its own link and optional quota:

```bash
sudo emx in user add 1 alice --cap 50GB
sudo emx in user ls 1
```

---

## Cloudflare WARP exit

Make an inbound's traffic leave the internet from a Cloudflare IP:

```
your client ──▶ emx inbound ──▶ warp (WireGuard, from this box) ──▶ Cloudflare ──▶ internet
```

```bash
sudo emx warp add                          # registers a free WARP device → entry "warp"
sudo emx in add gate --to xray:warp        # listener whose exit IP is WARP's
# or both at once:
sudo emx warp add --inbound gate
```

In the menu: *Entries → + Add Cloudflare WARP*, which offers to create the inbound right after.

emx registers the device with Cloudflare's client API itself (fresh key, no account needed) and
stores it as an ordinary WireGuard entry, so `entry ls`, `entry test`, `rename`, `rm` and the
`xray:NAME` / dialer refs all work on it. `--license KEY` applies a WARP+ key; `--dialer
xraysub:POOL` reaches WARP through a pool instead of straight from this box. If Cloudflare's API is
blocked from the box, register through a proxy exactly as with `emx update`
(`--proxy <socks inbound | HOST:PORT | URL>`, `EMX_PROXY`, `HTTPS_PROXY`).

The tunnel runs in xray's userspace stack (no kernel interface, no routes touched on the box) and
dials WARP's endpoint by IP. Destination names are resolved on this box.

---

## Caddy + Cloudflare + XHTTP

`vless-caddy-xhttp` puts Caddy in front: Caddy owns Cloudflare's proxied ports and terminates TLS,
then forwards VLESS/XHTTP to xray over a Unix socket. The client link uses the domain on port 443.

Generated site addresses: HTTP `80, 8080, 8880, 2052, 2082, 2086, 2095`, HTTPS
`443, 2053, 2083, 2087, 2096, 8443`
([Cloudflare's list](https://developers.cloudflare.com/fundamentals/reference/network-ports/)).

Before starting: point the domain's DNS record at this server, use an SSL/TLS mode that validates the
origin if Cloudflare proxies it, open those TCP ports (80 and 443 at minimum), and run the root
system service.

```bash
sudo emx caddy install                      # official Debian/Ubuntu package
sudo emx in add edge -t vless-caddy-xhttp --domain x.example.com --to direct
```

UUID, email, path, socket and client link are generated; `--to master:NAME` routes through a master
instead of this server's IP. Multiple domains are just multiple inbounds. Override explicitly with
`--path /p/ --email you@example.com --xhttp-mode packet-up`.

emx validates and applies the Caddyfile itself when it runs as root. Manually:

```bash
sudo emx caddy print       # preview the generated config
sudo emx caddy domains     # domain, path, inbound
sudo emx caddy apply       # validate, back up, write, reload
sudo emx caddy status      # service state + config mode
sudo emx caddy enable | disable
```

### Sharing a Caddy that already serves other sites

emx reads `/etc/caddy/Caddyfile` before writing and picks a mode (`emx caddy status` shows it):

| Mode | Caddyfile is | emx does |
|---|---|---|
| owned | missing, the package default, or generated by emx | replaces it (old one backed up); disables Caddy when no inbound remains |
| shared | your file, with `import emx.caddy` | writes only `/etc/caddy/emx.caddy`, validates + reloads your whole Caddyfile, never stops Caddy |
| foreign | your file, no import | refuses to touch it |

To add emx to an existing Caddy:

```bash
sudo emx caddy attach      # back up Caddyfile, append `import /etc/caddy/emx.caddy`, validate, reload
```

If any step fails, both files are restored and the running Caddy is unchanged. Your own site blocks
are never edited. To undo, delete the import line and run `caddy reload`.

`attach` defaults to `--ports standard` (80 + 443 only), so emx doesn't take the extra Cloudflare
ports away from other services. Switch later with `sudo emx caddy apply --ports cloudflare|standard`;
the choice is saved in the generated file. Don't give an emx inbound a domain your Caddyfile already
serves: Caddy rejects the duplicate site and emx rolls back. `sudo emx caddy apply --force`
replaces a foreign Caddyfile instead (backed up first).

emx manages the `caddy` systemd unit and reloads through Caddy's admin API (`localhost:2019`). A
Caddy in Docker or under another unit isn't supported: two Caddy processes can't share ports 80/443.

Edit an inbound later with `sudo emx in edit <id>` (or *Inbounds → Edit JSON*). Changing UUID, path
or domain means re-importing the client link; changing the email changes the stats key.

---

## Updating

```bash
sudo emx update              # download, replace the binary, restart everything, verify
sudo emx update --check      # report only
sudo emx update --proxy tg   # fetch only through your socks inbound named "tg"
```

**Your configuration survives an upgrade.** Older builds could keep the database under an inherited
`HOME` / `XDG_DATA_HOME` and their socket under `/run/user/0/emx`. On first start the daemon **copies**
a database found in one of those layouts into the current location (the original is never deleted),
and `emx update` / `emx restart` stop a daemon still running under the old layout. Verify with:

```bash
sudo emx xray paths          # database / socket / config in use
sudo emx in ls               # should be exactly what you had
```

If it adopted the wrong one, the old file is still there — import it with `sudo emx config import`.

**Nothing to do after `emx update`.** It rewrites a stale systemd unit (and reloads systemd), stops
leftovers from the old build (a daemon from an older layout, orphaned xray), restarts the daemon —
through systemd when a unit is installed, and also when the daemon wasn't running at all — then waits
until the new daemon answers with the new version and its xray is serving. If any of that fails, the
command fails and says why (xray's own reason included). Run on an already-current binary, it still
restarts a daemon that is older than the binary, or starts one that is down. `--no-restart` skips
all of it.

The daemon also checks for releases every 6h and flags it in `emx status`.

`emx update` goes to GitHub directly. When that fails it uses your own configs by itself: every enabled
entry and master in the running xray is tested, and the download goes through the ones that reach
GitHub, moving to the next whenever one drops. The download is bounded by progress, not a stopwatch: a
connection that breaks or goes silent for 30s is replaced and the transfer resumes where it stopped; it
gives up only after 6 attempts in a row bring nothing new.

To use one specific proxy and nothing else, pass `--proxy`: an inbound name (port + credentials looked
up for you; must be enabled, socks, and aimed at a master or entry), a `HOST:PORT`, or a full
`socks5h://` / `http://` URL. Prefer the environment over flags — a flag is visible in `ps`:

```bash
EMX_PROXY=tg EMX_PROXY_USER=alice EMX_PROXY_PASS=s3cret sudo -E emx update
```

`HTTPS_PROXY` / `HTTP_PROXY` are honoured too.

### Installing a build you uploaded

Without GitHub, from your own build or a downloaded release archive:

```bash
make build-linux && scp dist/emx-linux-amd64 my-vps:            # on your computer (ARCH=arm64 for arm)
chmod +x emx-linux-amd64 && sudo ./emx-linux-amd64 install      # on the server
```

Once this version is installed, `sudo emx install [file or folder]` also works: given a folder (default:
the current one) it takes the newest upload, and release `.tar.gz` files work as they are. Also in the
TUI: Restart → Install an uploaded build.

### What protects your data

`emx update` and `emx install` copy the database to `backups/` beside it before changing anything (the
last 5 are kept) and stop if that fails. Afterwards they check that the new daemon and xray run and that
no configuration row is missing; if not, the previous build is put back. `sudo emx install --previous`
goes back by hand.

---

## Concepts

| Thing | What it is |
|---|---|
| **Entry** | An outbound — a remote server this box dials. Needs an inbound to feed it traffic. |
| **Master** | An entry with a `Dialer`: its transport tunnels through a node pool via `dialerProxy`. |
| **Subscription** | A URL yielding a volatile pool of nodes. Only usable inside a master's dialer. |
| **Node** | One pool member, ranked by the burst observatory's rolling pings. Never listens on a port. |
| **Inbound** | A listener you expose, routed to a **Target**. |
| **User** | An extra client on an inbound — own credential/link, own traffic, optional byte cap. |
| **Target** | `master:NAME` (fastest node) · `xray:NAME` (one entry) · `vpn:NAME` (out a VPN tunnel emx controls) · `iface:NAME` (out a chosen network interface) · `reverse:NAME` (through the external server of a [reverse tunnel](#reverse-tunnels)) · `direct` (this server's IP). |

`iface:NAME` sends an inbound's traffic straight out of one network interface of this server — a
second uplink, a VPN tunnel such as `wg0` — instead of the default route: xray binds the sockets to
that device (`SO_BINDTODEVICE` on Linux), so the exit IP is that interface's. Like `direct` it
egresses from this box, just by another door. DNS lookups for domain targets still use the system
resolver. `emx in interfaces` lists what this server has; the interface must exist when the target
is set. If it disappears later, the inbound is blocked until it returns (emx checks every 2 seconds)
instead of falling back to the default route. Change any inbound's target live with
`emx in target <id> <target>` or TUI → inbound →
"Change target" (which also offers a network-interface picker); no restart, existing connections
finish on the old path.

Dialer refs, comma-separated: `xray:NAME`, `xraysub:NAME` (`proxy:NAME` not supported). A master may
mix refs. Masters naming the same refs (in any order) share one slot — one set of member outbounds,
one set of observatory pings — so ping cost scales with unique pools, not masters. Each still keeps
its own `dialer-<master>` outbound and its own balancer, because a node that carries one master can
fail another. Past 32 unique pools a master's dialer is pointed at
the blackhole (fails closed) rather than dialing off this box.

---

## CLI reference

```
emx start | stop | restart | status         daemon lifecycle
emx restart --xray                          cycle only the xray child
emx version

emx sub add <name> <url> | ls | rm <id> | rename <id> <name>
emx sub info <name>                         metadata card: quota, expiry, last fetch
emx sub set <id> [--interval S] [--cap N] [--ua UA] [--strategy auto|stable|agile|manual]
emx sub pin <id> <fingerprint>... | unpin <id> [fingerprint...]
emx sub enable <id> | disable <id> | refresh [id]
emx sub nodes <id>                          fingerprint, active, disabled, latency
emx sub node-enable | node-disable <subid> <fingerprint>    durable across refreshes
emx sub test <id> [fingerprint]             real latency per node (persisted)

emx entry add <name> --link <share> | --outbound <json> [--dialer <refs>] [--mux]
emx entry mux <id> on|off                   multiplex streams over a few tunnels (per entry)
emx entry dialer <id|ids|masters|all> [refs…] [--add R] [--rm R] [--clear]   show / change dialers
emx entry link <id|ids|masters|all> [--qr]   export share links (one per line)
emx entry ls | rm <id> | rename <id> <name> | duplicate <id> [name] | edit <id>
emx entry test [id]
emx entry address <id> <ip> [--vpn NAME | --iface IF]    move a Cloudflare-fronted entry to another edge IP
emx entry spoof <id> <[method:]domain|none>     show the network a fake SNI first
emx entry via <id> <vpn:NAME|iface:NAME|none>   reach its server through a VPN or interface, live
emx reverse                                  reverse tunnels, step by step
emx entry add <name> --link <link> --reverse direct    external end of a reverse tunnel
emx scan [entry-id] [--vpn NAME | --iface IF] [--ips FILE] [--per-24 N | --all] [--rate N] [--test N] [--download] [--spoof SNI] [--apply] [-o FILE]
```

### Clean Cloudflare IPs

Any Cloudflare edge address serves any site behind Cloudflare, but networks block or throttle many
of them. `emx scan <entry-id>` finds the ones that work from this server:

1. Connects to 3 random addresses in every /24 of Cloudflare's published ranges, on the entry's port
   (about 18,000 addresses, 10 seconds at the default 2,000/s). `--all` tries all 1.5 million.
2. Sends one tiny request through the entry via each of the 199 fastest that answered (`--test N`),
   and via its current address for comparison. This drops addresses that connect but carry nothing.
   `--download` tests with 64 KB instead: slower, but it also drops throttled ones.
3. Measures the 5 best again on their own, ranks them, and offers to switch. `--apply` takes the best without asking.

Only the address changes; SNI, Host, port and credentials stay. The entry must be ws, httpupgrade,
xhttp or gRPC (not REALITY), and not a master: pool nodes dial a master's server, not this box.

`--vpn office` scans and tests through that VPN, and the entry uses the VPN from then on when you
switch, so the address is used on the path it was tested on. Without it the entry's own way out is
scanned. `--iface ppp0` does the same by interface. `--ips FILE` takes IPs, CIDRs, `A-B` ranges or
`masscan -oJ` output; `-o FILE` saves everything that answered in the masscan layout. masscan itself
isn't needed: the scan uses ordinary connections, which work over VPN interfaces and without root.
A high `--rate` can fill the connection-tracking table of a small server that is also carrying
traffic.

To scan like masscan, every address and only who answers:

```bash
emx scan -p 2087 --ips ranges.txt --all --rate 7000 -o cf_clean.json
# = masscan -p2087 -iL ranges.txt --rate 7000 -oJ cf_clean.json
```

**In the TUI:** `emx` → **☁ Cloudflare IPs** (or an entry's **☁ Cloudflare IP**). Tick one or more entries,
then the ways out to try: the default route, your VPNs (stopped ones are connected) and tunnels emx
doesn't manage, such as `tun0`. Each is scanned and tested by itself, since networks block different
addresses. Then choose where the addresses come from:

| | |
|---|---|
| Quick scan | one address per /24, until 10 carry traffic |
| Thorough scan | 3 per /24, until 20 pass a 64 KB download, so throttled ones are left out |
| Full scan | every address of your file or of Cloudflare, at the rate you set, saved as masscan JSON; your answers are offered again next time |
| Enter addresses | IPs, CIDRs, `A-B` ranges or domains; a pasted list works too |
| From a file | a list with an IP or range such as `192.0.2.0/24` per line, or a `masscan -oJ` result. Files in the current and home folders that hold one are offered |
| Saved addresses | the ones that worked before by the same way out |

They are tested through the entries themselves. With several entries, each address shows which of them
it works with, and choosing one sets it on those, together with the way out it was found by. Esc stops a scan or test and carries on with what was
found. A master's address can only be entered, not tested: its pool's nodes dial it. **Scan a port** is
the full scan without an entry.

### Fake SNI

For networks that block sites by TLS server name (SNI). Ahead of every connection to the entry's
server, emx sends one forged packet that names a site the network allows. The server drops it, so the
entry works as before.

```bash
emx scan 3 --spoof www.example.com              # does it help here? compare with a plain scan
emx entry spoof 3 www.example.com               # use it (none = off)
emx scan 3 --vpn office --spoof www.example.com # combines with VPNs and clean IPs
```

The method says why the server drops the packet; write it before the domain, as in
`ttl8:www.example.com`:

| Method | The forged packet | |
|---|---|---|
| `auto` *(default)* | has an old timestamp and an unexpected TCP signature | looks valid to filters that follow the connection |
| `ts` / `md5` | only the one or the other | for networks that drop packets with one of them; some servers read `md5` ones |
| `ttlN` | travels only N hops | N must reach the filter but not the server |
| `seq` | has an old sequence number | filters that check sequence numbers ignore it |

None of this is certain: what works depends on the network and changes over time. It works for TLS and
REALITY entries over tcp, ws, gRPC, httpupgrade or xhttp (not HTTP/3), over IPv4, and needs Linux with
the daemon running as root. If the packet can't be sent the connection is dropped, so the real name
never goes out alone. xray itself is unmodified: it connects to a relay in emx on this machine.

### Finding the best route in the TUI

`emx` → **⚡ Find the best route** does all of the above in one go. Choose an entry, tick the ways out to
compare (the default route and any VPNs; stopped ones are connected), and optionally a domain for a
fake SNI. emx scans and tests every combination, about 10 seconds each, shows them in one table,
and switches the entry to the one you pick:

```
ROUTE              FAKE SNI         WORKING   BEST ADDRESS  TIME
vpn:office         off              61 of 64  104.17.9.20   92ms
vpn:lab            www.example.com  58 of 64  104.18.3.77   140ms
the default route  off              none      timeout
```

Entries that aren't behind Cloudflare can be compared too, by their own address only.

`emx entry link` rebuilds each entry's share link (vless/vmess/trojan/ss/hysteria2) from its
current outbound, so edits made after adding it are included: `emx entry link all > links.txt`
exports everything, `emx entry link 3 --qr` shows one as a QR code (also in the TUI: Entries →
entry → Show link / Show QR code). Entries with no link form (freedom, wireguard, …) are
reported on stderr. Dialer and mux live in emx, not in the link.

A master's dialer can name several subscriptions and entries (e.g. `--dialer
"xraysub:mysub,xraysub:backup,xray:my-vps"`, or check them in the TUI's Entries → master → Dialer
list). They merge into one pool: the master's balancer picks across every node of every ref, so a
dead or empty subscription doesn't take the master down. `emx entry dialer 3 --add xraysub:backup`
edits an existing master live; `--clear` turns it back into a plain entry (refused while an inbound
targets it as `master:NAME`).

Several at once: `emx entry dialer 3,5,7 --add xraysub:backup`, `emx entry dialer masters --rm
xraysub:mysub` (`--rm` skips entries without that ref), or TUI Entries → ⇄ Bulk change dialers (check
entries, pick add / remove / replace / clear, check refs, confirm the preview). The batch is
validated as a whole — including cycles between the edited entries — and nothing is written if any
entry is refused; otherwise all of it applies in one live reconcile. (Names and ids above are
examples.)

Renaming an entry or subscription updates everything bound to its name in one step: masters'
dialer refs (`xray:NAME`, `xraysub:NAME`), inbound targets (`master:NAME`, `xray:NAME`) and the
entry's traffic history. A pool keeps its slot, node ranking and parked nodes across the rename,
and it applies live.

```
emx vpn find                                VPNs configured on this server
emx vpn add [name] [--from NAME] | ls | rm <name>
emx vpn start | stop | restart <name>       restart --services: its daemons too

emx warp add [name] [--inbound NAME [-t TEMPLATE]] [--license KEY] [--dialer REFS] [--proxy P]

emx in add [name] [-t TEMPLATE] [--to TARGET] [--host H] [--port N] [--front DOMAIN [--front-addr IP[:PORT]]] [--path P]
emx in front <id> <domain>|off [--addr IP[:PORT]] [--path P]   links go through your own HTTPS proxy
                  [--domain D] [--path P] [--email E] [--xhttp-mode MODE]
emx in ls [--links] | rm <id> | qr <id> | duplicate <id> [name] | edit <id>
emx in disable <id> | enable <id>           stop serving without removing (port, keys, users kept)
emx in target <id> <master:NAME|xray:NAME|vpn:NAME|iface:NAME|direct>   change egress, live
emx in interfaces                           network interfaces for iface: targets
emx in user add <inbound-id> <name> [--cap 10GB]
emx in user ls <inbound-id> | rm | enable | disable <user-id>
emx in user qr <inbound-id> <user-name>

emx traffic [--window 24h|7d|all] | traffic retention [days]
emx speed                                   live ↑/↓ throughput
emx config export [-o file] | import <file> [--replace]

emx xray config | logs [-a] [-n N] [-f] | logcap [MB] | paths | restart
emx xray reap                               stop orphaned xray left by a killed daemon
emx loglevel [debug|info|warning|error|none]
emx probe-interval [seconds]                observatory ping cadence (default 10)

emx caddy install | print | domains | apply | attach | enable | disable | status
emx template ls | winner | ui
emx health [master|sub|entry] [--window 30m]
emx sub health <name>                       per-node pool health timeline (last 30m)
emx auto-strategy [--window 10m] [--flips N] [--flapping PCT] [--pick-loss N] [--calm 30m] [--defaults]
```

Run any group without a subcommand on a terminal for its menu; on a pipe it prints help.

### Reverse tunnels

Two servers, for when the one your users can reach has no free internet:

```
users → INTERNAL server ⇐ tunnel ⇐ EXTERNAL server → final internet
```

The **external** server gives the final internet. It dials the internal one (VLESS reverse over XHTTP)
and keeps that connection open. The **internal** server is where users connect; it needs no way out.

Run `sudo emx reverse` on **either** server and say which one it is. The setup ends with one line to
paste on the other server:

| Started on | You carry | To |
|---|---|---|
| internal | the tunnel's `vless://` link | external |
| external | a setup code, `emx-tunnel-…` (holds the private key) | internal |

How the external server reaches the internal one:

- **REALITY**: no domain. The internal server must be able to open a real HTTPS site at any time; the
  setup checks this and asks for another one, for example a domestic site, when it can't.
- **TLS, self-signed**: no domain, and works when the internal server can open nothing at all.
- **Caddy + domain**: optional, for HTTPS on 443 behind a Caddy that emx sets up on the internal server.
- **My own Caddy**: a Caddy or nginx you already run, with a real certificate. You give the domain on
  the certificate, and the IP to dial when that differs. emx listens on `127.0.0.1` (or on a public
  port with TLS, when that Caddy is on another machine), puts the proxy's address in the link and
  prints the `reverse_proxy` line for your Caddyfile. It never edits that Caddy.

Users connect to the internal server by any protocol and port, with as many inbounds as you like; only
the tunnel itself goes through the proxy.

For a tunnel or any other inbound you already have: `emx in front <id> <domain> [--addr IP[:PORT]]
[--path /api]`, or `off`. The link then carries the proxy's address, port, name and path, never the
inbound's own.

On the internal server, *Test* shows whether the external one is connected and the IP sites see. Any
inbound uses the tunnel with target `reverse:NAME`. While it is down those inbounds are blocked; they
never use the internal server's own IP. On the external server the traffic leaves by its own internet
or by any other target (an entry, WARP, a VPN); with its own internet, users can't reach the external
server itself or its private network. Changing or removing the external end restarts xray there,
because xray keeps a tunnel open otherwise.

### VPN tunnels

emx runs VPNs as plain network interfaces, several at once, and sends chosen inbounds or entries out
through them. The server's own traffic stays where it is. Supported: L2TP over IPsec (strongSwan +
xl2tpd), OpenVPN systemd units, and Cisco AnyConnect through `openconnect`.

```bash
emx vpn find                                         # L2TP and OpenVPN configured on this server
emx vpn add office                                   # control one of them (nothing connects yet)
emx vpn add lab --openconnect /root/vpn.config       # AnyConnect: what you run as openconnect --config
emx vpn start office                                 # connect, and keep connected
emx in target 2 vpn:office                           # inbound 2 leaves by the VPN
emx entry via 3 vpn:lab                              # entry 3's server is reached through the VPN
emx scan 3 --vpn lab                                 # find a clean Cloudflare IP through the VPN
```

- **Only an interface.** VPNs like to take over the default route, which would cut off SSH and move
  everything into the tunnel. emx starts each one without routes: `nodefaultroute` in the pppd options
  file (L2TP), `--route-noexec` in a systemd drop-in (OpenVPN), and a network script that only sets
  the address (openconnect, so its DNS servers are ignored too). `emx vpn rm` undoes these. A VPN that
  was already connected with the default route is reconnected without it, and one that takes it anyway
  is disconnected with an error.
- **Stays up.** A started VPN is checked every 10 seconds and reconnected when it drops, with a delay
  that grows from 10 seconds to 5 minutes. It also survives an emx restart. `emx vpn stop` ends that.
- **Fails closed.** While a VPN is down, its inbounds and entries are blocked; they never use the
  server's own IP. They follow the tunnel if it comes back under another name (`ppp0`, then `ppp1`).
- **Restart.** `emx vpn restart office` reconnects. `--services` also restarts strongSwan and xl2tpd,
  for when they are stuck; every other tunnel on them drops too.

`emx vpn add --openconnect` asks for the password (or takes `--password-file`; leave it empty if the
config needs none) and stores it in a file only root can read; `emx vpn password` changes it. Backups
don't contain it. A refused login isn't retried, so the account isn't locked. VPNs that want a new
one-time code for every connection can't reconnect on their own. Hysteria entries can't use a VPN:
xray ignores the interface for them.

It needs Linux and a daemon running as root. TUI: main menu → VPNs.

### Templates

REALITY keypairs, self-signed certs (`xray tls cert`, no domain needed), UUIDs and shortIds are all
generated. `emx template ls` for the live list.

Self-signed links **pin the certificate**: `pcs=<sha256>` (xray v26+ `pinnedPeerCertSha256`; hysteria2
`pinSHA256`), plus `allowInsecure=1` / `insecure=1` for clients on an older core. xray v26 refuses a
config that contains `allowInsecure` at all, so emx never puts it in one: links you import are
parsed to `pcs`/`vcn` pinning, and a link with only `allowInsecure` verifies its certificate
normally. Every template's own link is tested end to end against the real xray.

A REALITY inbound borrows its `dest` server's TLS handshake on every connection, so the box must be
able to reach it (default `www.microsoft.com:443`); if it can't, every REALITY connection fails.

| Name | Transport | Security |
|---|---|---|
| `vless-reality` *(default)* | tcp (vision) | REALITY |
| `vless-reality-grpc` / `-xhttp` | gRPC / XHTTP | REALITY |
| `vless-tls` / `-ws` / `-grpc` / `-xhttp` / `-httpupgrade` | tcp / ws / gRPC / XHTTP / HTTPUpgrade | self-signed TLS |
| `vless-caddy-xhttp` | XHTTP over a Unix socket | TLS terminated by Caddy |
| `vmess-tcp` / `vmess-ws` | tcp / websocket | none (CDN-friendly) |
| `vmess-tls-ws` | websocket | self-signed TLS |
| `trojan-tls` / `-ws` | tcp / websocket | self-signed TLS |
| `hysteria2` | QUIC | self-signed TLS |
| `socks` / `socks-public` | tcp loopback / `0.0.0.0` | none / username+password |

`socks-public` prints both a `socks://` link and a `tg://socks?…` link for Telegram. (MTProto proxies
aren't supported — xray-core can't serve them.)

---

## How it works

xray's `dialerProxy` can't point at a balancer, so the tunnel is a loopback cascade:

```
master outbound
  sockopt.dialerProxy → "dialer-<master>"      (stable vless outbound, user dialer-<master>)
    → 127.0.0.1:<slotPort>                     (slot vless inbound, one client per master)
      → routing: slotN-in + user dialer-<master> → balancerTag slotN-bal-<master>
        → spreads over that master's best 2 slotN-out-<key> members → the node outbound
```

The hop is vless rather than socks because socks loses the user on UDP, which a WireGuard (WARP)
master sends.

Members share the `slotN-out-` tag **prefix**, so the balancer and the shared observatory adopt
live-added members with no reload.

**Which nodes carry a master.** xray's own `leastLoad` ranks nodes by RTT *jitter*, not latency (a
steady 900ms node beats a 90ms one that wobbles), so it only picks until the daemon has data. The
daemon scores every member from the observatory (latency and success rate over time, stickiness
against flapping) and hands xray its pick: the best 2 become the balancer's selector under
`random`, which still skips any member whose last ping round failed, and the 3rd is a hot spare set
as `fallbackTag` — probed, carrying nothing until both active nodes are down. So a dying node is
dropped by xray within one ping round, without waiting for the daemon, and losing both active
nodes lands on one that was answering. A pool keeps its slot index across changes, so adding a master
never renumbers another pool's slot.

**Each master is checked through each node.** A ping proves a node answers, not that it carries a
master. Some networks let a connection to a node start and cut it after a few KB, so a tiny ping
reply passes (and looks fastest) while a TLS handshake or any real transfer dies. And a node can
reach one master's server and not another's. So every minute the daemon looks for due pairs and, in a
throwaway xray (the live one is never touched), chains a master's real outbound through a node
and downloads 64 KB over HTTPS through the pair; a stall is a failure. Per master it covers its
current pick, then the pool's ranking until 4 nodes not known to fail it are covered, each
re-probed every 10 minutes. The verdicts rank that master's own balancer: a node that fails the
master is never one of its active nodes nor its spare while any other node might carry it, and a
node proven to carry it ranks above unproven ones by the chain latency. When every node probed for
a master fails in the same round, the master's own server is blamed, not the nodes (each round
re-probes the master's best proven node as the control). Verdicts expire after 30 minutes and are
cleared when this box's addresses change or the uplink comes back after every node looked dead.
Manual pools are left alone (the pins are the pick). `journalctl -u emx` logs each verdict change
(`chain probe: M via node: does NOT carry it (stalled after 3 KB …)`), and `emx winner` shows each
master's own nodes.

**xray is restarted only when unavoidable.** Every change — adding/editing/removing an entry,
inbound, user or master, a subscription refresh, a node toggle — regenerates the config, diffs it
against the one xray is running, and applies the difference through the api: inbounds/outbounds
replaced by tag (`adi`/`rmi`/`ado`/`rmo`), routing rules + balancers swapped whole (`adrules`).
Connections through anything that didn't change are untouched. A restart happens only when:

- a section the api can't change differs (log level, probe interval, policy, stats, metrics);
- a client credential is **revoked** (user disabled/removed/over quota, password or UUID changed,
  authenticated inbound removed) — xray keeps sessions an inbound already accepted across an api
  replace, so only a restart actually cuts the revoked client off;
- or an api call fails (the restart converges from any partial state).

`emx status` shows how many changes went live vs. needed a restart.

**A master's dialer change moves its clients at once.** xray never moves a connection that is
already open, so after a master's dialer changes its old connections would keep riding the old
pool (and hang until the idle timeout if that pool is dead). On Linux each master's dialer hop
leaves from its own loopback address (`127.64.0.0/10`, derived from its name), so right after the
live apply the daemon closes exactly that master's old connections: socket destroy
(`CONFIG_INET_DIAG_DESTROY`, like `ss -K`), or on kernels without it `pidfd_getfd` + shutdown on
xray's sockets. The apps behind them reconnect within a second, onto the new dialer; the client's
VPN stays up, and every other master's connections — including masters sharing the old pool — are
untouched.

### Fail closed, never direct

An inbound routed through a master must never egress from this box's IP. The rules:

- `block` is `outbounds[0]`, so any routing miss hits a blackhole (xray's default handler).
- A pool member must be a proxy protocol (vless, vmess, trojan, shadowsocks, socks, http, hysteria,
  wireguard). A `freedom` entry is refused as a dialer ref and dropped from a pool if edited later.
- A master itself can't be hysteria: xray's hysteria client ignores `dialerProxy` and would dial its
  server straight off this box. Adding, editing or importing one is refused; one already stored is
  generated as a blackhole. Hysteria works fine as a pool member or as a plain `xray:` target.
- Each balancer falls back to the daemon's **spare** node (never one that failed the master's chain
  probe) once the pool is ranked, and to the pool's
  **first member** before that (right after a start, when nothing has answered a ping yet) — so a
  restart doesn't black out masters until the first ping — and to `block` only when the pool is
  empty.
- An enabled master always gets a slot, even with zero members, so the `dialerProxy` hop never
  disappears.
- A live apply adds before it removes, so a full pool rotation is never empty mid-flight, and takes
  a master down before replacing its `dialer-<master>` outbound (bringing it back after), so a master
  never exists without its dialer hop.

`emx status` and `emx winner` report how many pool members answer pings and which ones the master
is spread over; `emx in ls` marks the inbounds
that legitimately use this server's IP. The burst observatory pings every member every 10s (rounds
of 2 HTTPS pings to `https://www.gstatic.com/generate_204`, 5s timeout — HTTPS so a node that
breaks TLS doesn't pass on plain HTTP) and a node that fails a whole round is skipped until it answers again —
within ~20s of dying; `emx probe-interval` changes the cadence (5–3600s).

`emx health` (TUI: main menu and each subscription → "Pool health") draws the last 30 minutes of
every pool, one strip per node from oldest to now: alive, dead, both within one column (a flap),
parked, not yet pinged, and rounds where nothing anywhere answered (this box's uplink, left out of
the stats). Each node shows its uptime, alive↔dead flips and average RTT; each pool how often its
whole pick (active pair + spare) was dead at once and for how long, and its churn (share of nodes
that flipped). A stable pool shows long solid strips; a pool whose nodes come and go in waves shows
many flips and pick losses. History is in memory and starts over with the daemon.

**Switch strategy** (per subscription: `emx sub set <id> --strategy …`, TUI → "Switch strategy"):

- `stable` — for pools whose nodes stay up or down for long stretches. The daemon ranks members
  over time (smoothed success rate and latency), keeps a sticky active pair plus a spare, and parks
  nodes that stay dead (below).
- `agile` — for pools whose nodes come and go in waves a minute or so apart. No parking (a pool
  turning agile gets its parked nodes back at once) and no smoothing: the balancer spreads over
  every member alive in the latest round, fastest first, up to 4, with the next live one as spare.
  When a member carrying traffic dies, the daemon closes its connections to that node's server
  (Linux) so apps reconnect onto a live node within seconds instead of hanging until the idle
  timeout. An endpoint a live node also uses (CDN-fronted nodes often share one) is left alone.
- `manual` — routes only through the nodes you pin: `emx sub pin <id> <fingerprint>...`,
  `emx sub unpin <id> [fingerprint...]` (all when none given), or TUI → nodes → Pin. Traffic
  spreads over the pins and never leaves them (if every pin is dead it fails inside them rather than
  switching); no parking. Pins are durable by fingerprint (they survive a refresh), a pinned node is
  always loaded even past the node cap, pinning enables a disabled node and disabling unpins it.
  Moving a pin applies live and closes the connections on the nodes no longer pinned (Linux), so
  apps move within seconds. A manual subscription with no pinned node in its pool runs stable.
- `auto` (default) — the daemon picks per pool from its health history. A pool starts stable and
  goes agile as soon as it is seen flapping within the last 10 minutes: its whole pick (active nodes
  + spare) died at once twice, or 30%+ of its nodes (at least two) flipped alive↔dead twice or more.
  It goes back to stable only after 30 minutes without flapping, so a pool on the edge doesn't
  bounce. Each switch is logged with its reason, and `emx health` shows it
  (`auto → agile · …`, `agile since 12:03: 3/7 nodes flipped …`). The thresholds are tunable with
  `emx auto-strategy` (`--window --flips --flapping --pick-loss --calm`, `--defaults` to reset);
  they apply on the next poll. In memory: a daemon restart starts every auto pool stable again.

A pool drawing on several subscriptions follows `manual` if any of them is manual (pins are an
explicit order), else the most aggressive among them: `agile` if any is set agile, else the auto
classifier's call if any is on auto, else `stable`. A pool of
entries only (no subscription) is auto. Changing a strategy applies live.

### Health, testing, accounting

- **xray checks every config before it is applied** (`xray run -test`). A pool node it refuses
  (a field this xray version rejects, a broken transport) is left out of its pool with xray's reason
  — `emx sub nodes <id>` shows it — and everything else applies. Any other refused change (an entry,
  an inbound) is not applied at all: the running xray keeps serving, and `emx status` plus the
  command's error name the object and the reason.

- **Watchdog** restarts a crashed xray with backoff. Separately the daemon calls xray's local stats
  API every 30s and force-restarts after three consecutive failures; `emx status` shows
  `health: responsive` and the health-restart count.
- **Stuck-traffic recovery**. An answering API doesn't prove traffic passes, so every 2 min the
  daemon also downloads 64 KB through the running xray (about 45 MB a day per WireGuard exit, plus
  the same once for the pools). If no master gets through three rounds in a row while the nodes in
  use work when dialled directly, xray is restarted. A WireGuard exit (WARP) that fails three rounds
  while the box itself is online is reconnected on its own, leaving other connections alone; if
  that doesn't help and it worked before, xray is restarted once. Repeats back off from 30 min to
  6h. Look for `path check:` and `exit check:` in the daemon log. Use each WireGuard key on one box
  only: a second session on the same key cuts the first one off.
- **Dead nodes are parked** (stable pools). xray's metrics endpoint (loopback, from `11933`) exposes the burst
  observatory's per-node pings; every 30s the daemon reads it, and a node whose every ping failed
  for 15 min is left out of its pool (a live outbound removal). It returns on trial after 30 min,
  doubling per failed trial up to 6h; one good ping clears its record. Never parked without a live
  sibling in the same pool (all-dead = this box's uplink) and never the last member. In memory
  only. `emx sub nodes <id>` shows parked nodes, `emx status` the count.
- **No orphans**: the xray child gets `Pdeathsig`, so a SIGKILLed or OOM-killed daemon takes it down
  too. Any orphan that predates this is reaped when the daemon starts and by `emx update` /
  `emx restart`; `emx xray reap` does it on demand. Orphans matter because the listeners share the
  port, so an old one keeps answering a share of the connections with an old config. Only xray
  started from emx's own cache path is ever signalled.
- **`emx sub test` / `emx entry test`** never touch the live xray: a throwaway xray gets one no-auth
  socks inbound per config on ephemeral loopback ports (a master's `dialerProxy` hop is stripped) and
  the probe URL is fetched through each concurrently, in batches of 24 with halving retry. Results
  persist per fingerprint. Different measurement from `emx winner`, which is the observatory's.
- **Mux (opt-in per entry)**: `emx entry mux <id> on` turns connections through that entry into
  streams inside a few long-lived tunnels (no fresh handshake per connection; shared fate if a
  tunnel breaks). Applied only to VMess, VLESS without an XTLS flow, and Trojan over
  non-multiplexing transports (not gRPC/XHTTP/H2/QUIC), never over a `mux` block you wrote, with
  UDP/443 skipped; `emx entry ls` says why it doesn't apply to an entry.
- **Connection policy**: idle connections live 30 min (`connIdle 1800`, xray's default 300s cut SSH,
  IMAP IDLE and push sockets), 8s handshake, xray's default half-close timers. Byte accounting is
  unaffected, and quota cut-offs restart xray, so a revoked user never lingers on an idle socket.
- **Traffic**: stats are always enabled; counters are sampled every minute (reset-safe) into hourly
  buckets + lifetime totals. The gRPC api binds a loopback port from `11932`, advancing if taken.
- **Bounded disk**: logs roll at `emx xray logcap` (default 50 MB each, `0` disables); hourly buckets
  are pruned to `emx traffic retention` (default 8 days).

### Paths

```
data     $XDG_DATA_HOME/emx      sqlite database
state    $XDG_STATE_HOME/emx     xray access/error logs
cache    $XDG_CACHE_HOME/emx     extracted xray binary + geo data
runtime  $XDG_RUNTIME_DIR/emx    control socket, pid, generated config.json
```

Root pins data/config/state/cache under `/root` and runtime under `/tmp/emx-0`, ignoring XDG and
`TMPDIR`. Other users follow XDG, falling back to `/tmp/emx-<uid>`. A daemon starting on a new layout
adopts a database left by an older one, and a non-root run defers to the root instance
(`EMX_USER_SCOPE=1` overrides).

The daemon needs no privileges of its own — loopback listeners plus a child process — but root is
required for Caddy and `/etc/caddy/Caddyfile`.

---

## Development

```bash
make test          # unit tests (core/ is OS-agnostic)
make vet
make proto         # regenerate gRPC stubs after editing api/emx.proto
make build
make release BUMP=patch
```

Config generation is verified against the real xray binary (`xray -test`, binds nothing). The live
routing test is opt-in — it binds fixed loopback ports:

```bash
EMX_E2E=1 go test ./daemon/ -run EndToEnd
```

```
cmd/emx/     cobra CLI, bubbletea TUI, gRPC client
core/xray/   OS-agnostic: models, store, link parser, config Generate, dialer, keygen, templates
daemon/      supervisor, watchdog, xray api, gRPC server, scheduler, traffic sampler
api/         emx.proto + generated stubs
internal/    paths (XDG), xraybin (go:embed)
```

---

## License

[MIT](LICENSE)
