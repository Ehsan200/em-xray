package spoof

import (
	"encoding/binary"
	"math/rand/v2"
	"net"
	"net/netip"
)

// segment is one TCP data packet of a connection.
type segment struct {
	src, dst netip.AddrPort // IPv4
	seq, ack uint32
	stamped  bool   // the connection uses TCP timestamps
	stamp    uint32 // our current one
	md5      bool   // carry an MD5 signature option
	ttl      int    // hop limit; 0 => 64
	payload  []byte
}

// marshal returns the packet from the IP header on. The kernel fills in the IP
// checksum.
func (s segment) marshal() []byte {
	tcpLen := 20
	if s.stamped {
		tcpLen += 12
	}
	if s.md5 {
		tcpLen += 20
	}
	b := make([]byte, 20+tcpLen+len(s.payload))
	ip, tcp := b[:20], b[20:]
	src, dst := s.src.Addr().As4(), s.dst.Addr().As4()

	ip[0] = 0x45
	binary.BigEndian.PutUint16(ip[2:], uint16(len(b)))
	binary.BigEndian.PutUint16(ip[4:], uint16(rand.Uint32()))
	ip[6] = 0x40 // don't fragment
	ip[8] = 64
	if s.ttl != 0 {
		ip[8] = byte(s.ttl)
	}
	ip[9] = 6
	copy(ip[12:], src[:])
	copy(ip[16:], dst[:])

	binary.BigEndian.PutUint16(tcp[0:], s.src.Port())
	binary.BigEndian.PutUint16(tcp[2:], s.dst.Port())
	binary.BigEndian.PutUint32(tcp[4:], s.seq)
	binary.BigEndian.PutUint32(tcp[8:], s.ack)
	tcp[12] = byte(tcpLen/4) << 4
	tcp[13] = 0x18 // PSH, ACK
	binary.BigEndian.PutUint16(tcp[14:], 502)
	opts := tcp[20:tcpLen]
	if s.stamped {
		copy(opts, []byte{1, 1, 8, 10})
		binary.BigEndian.PutUint32(opts[4:], s.stamp)
		opts = opts[12:]
	}
	if s.md5 {
		copy(opts, []byte{1, 1, 19, 18})
		binary.BigEndian.PutUint64(opts[4:], rand.Uint64())
		binary.BigEndian.PutUint64(opts[12:], rand.Uint64())
	}
	copy(tcp[tcpLen:], s.payload)
	binary.BigEndian.PutUint16(tcp[16:], tcpChecksum(src, dst, tcp))
	return b
}

func tcpChecksum(src, dst [4]byte, tcp []byte) uint16 {
	sum := uint32(6) + uint32(len(tcp))
	add := func(b []byte) {
		for i := 0; i+1 < len(b); i += 2 {
			sum += uint32(b[i])<<8 | uint32(b[i+1])
		}
		if len(b)%2 == 1 {
			sum += uint32(b[len(b)-1]) << 8
		}
	}
	add(src[:])
	add(dst[:])
	add(tcp)
	for sum>>16 != 0 {
		sum = sum&0xffff + sum>>16
	}
	return ^uint16(sum)
}

func unmap(a net.Addr) netip.AddrPort {
	p := a.(*net.TCPAddr).AddrPort()
	return netip.AddrPortFrom(p.Addr().Unmap(), p.Port())
}
