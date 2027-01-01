package spoof

import (
	"errors"
	"fmt"
	"net"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Values of TCP_REPAIR and TCP_REPAIR_QUEUE, from linux/tcp.h.
const (
	repairOn       = 1
	repairOffQuiet = -1 // without the window probe that plain off sends
	repairOff      = 0
	recvQueue      = 1
	sendQueue      = 2

	infoTimestamps = 1 // TCPI_OPT_TIMESTAMPS
)

// Supported reports why fake SNIs can't be sent here, nil when they can.
func Supported() error {
	raw, err := rawSocket("")
	if err != nil {
		return fmt.Errorf("a fake SNI needs the daemon to run as root: %w", err)
	}
	return unix.Close(raw)
}

func bindControl(iface string) func(network, address string, c syscall.RawConn) error {
	if iface == "" {
		return nil
	}
	return func(_, _ string, c syscall.RawConn) error {
		var err error
		if cerr := c.Control(func(fd uintptr) { err = unix.BindToDevice(int(fd), iface) }); cerr != nil {
			return cerr
		}
		return err
	}
}

func rawSocket(iface string) (int, error) {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.IPPROTO_RAW)
	if err != nil {
		return -1, err
	}
	if iface != "" {
		if err := unix.BindToDevice(fd, iface); err != nil {
			_ = unix.Close(fd)
			return -1, err
		}
	}
	return fd, nil
}

// stale is how far back a timestamp is set, in milliseconds. Linux tolerates a
// little disorder, minutes at most.
const stale = 10 * 60 * 1000

// settle is how long the real data waits for a packet that gets no answer, so
// that it can't overtake it.
const settle = 30 * time.Millisecond

// inject sends payload on c as a packet the server won't read.
func inject(c *net.TCPConn, payload []byte, r Route) error {
	rc, err := c.SyscallConn()
	if err != nil {
		return err
	}
	seg := segment{payload: payload, md5: r.Method.Kind == "md5" || r.Method.Kind == "auto", ttl: r.Method.TTL}
	seg.src = unmap(c.LocalAddr())
	seg.dst = unmap(c.RemoteAddr())
	var info *unix.TCPInfo
	var serr error
	if err := rc.Control(func(fd uintptr) { info, serr = readState(int(fd), &seg) }); err != nil {
		return err
	}
	if serr != nil {
		return serr
	}
	switch r.Method.Kind {
	case "ts", "auto":
		// The server would read the packet: its kernel may not know MD5.
		if !seg.stamped {
			return errors.New("the server doesn't use TCP timestamps; try the md5 or ttlN method")
		}
		seg.stamp -= stale
	case "seq":
		seg.seq -= uint32(len(payload)) // ends where our data begins
	}

	raw, err := rawSocket(r.Iface)
	if err != nil {
		return err
	}
	defer unix.Close(raw)
	if err := unix.Sendto(raw, seg.marshal(), 0, &unix.SockaddrInet4{Addr: seg.dst.Addr().As4()}); err != nil {
		return err
	}

	if r.Method.Kind != "seq" {
		time.Sleep(settle)
		return nil
	}
	// The server answers a duplicate with an ACK, which says it has arrived.
	wait := min(2*time.Duration(info.Rtt)*time.Microsecond+50*time.Millisecond, time.Second)
	for end := time.Now().Add(wait); time.Now().Before(end); time.Sleep(time.Millisecond) {
		var now *unix.TCPInfo
		if err := rc.Control(func(fd uintptr) { now, serr = unix.GetsockoptTCPInfo(int(fd), unix.IPPROTO_TCP, unix.TCP_INFO) }); err != nil || serr != nil {
			return errors.Join(err, serr)
		}
		if now.Segs_in > info.Segs_in {
			break
		}
	}
	return nil
}

// readState fills in the connection's sequence numbers and timestamp.
func readState(fd int, seg *segment) (info *unix.TCPInfo, err error) {
	get := func(opt int) (v int) {
		if err == nil {
			v, err = unix.GetsockoptInt(fd, unix.IPPROTO_TCP, opt)
		}
		return v
	}
	set := func(opt, v int) {
		if err == nil {
			err = unix.SetsockoptInt(fd, unix.IPPROTO_TCP, opt, v)
		}
	}
	if info, err = unix.GetsockoptTCPInfo(fd, unix.IPPROTO_TCP, unix.TCP_INFO); err != nil {
		return nil, err
	}
	if seg.stamped = info.Options&infoTimestamps != 0; seg.stamped {
		seg.stamp = uint32(get(unix.TCP_TIMESTAMP))
	}
	if set(unix.TCP_REPAIR, repairOn); err != nil {
		return nil, fmt.Errorf("read the connection's state: %w", err)
	}
	set(unix.TCP_REPAIR_QUEUE, recvQueue)
	seg.ack = uint32(get(unix.TCP_QUEUE_SEQ))
	set(unix.TCP_REPAIR_QUEUE, sendQueue)
	seg.seq = uint32(get(unix.TCP_QUEUE_SEQ))
	// Left on, the connection would send nothing at all.
	if unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_REPAIR, repairOffQuiet) != nil {
		err = errors.Join(err, unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_REPAIR, repairOff))
	}
	return info, err
}
