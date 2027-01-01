package spoof

import (
	"unsafe"

	"golang.org/x/sys/unix"
)

func knowsMD5() bool {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM, 0)
	if err != nil {
		return false
	}
	defer unix.Close(fd)
	sig := &unix.TCPMD5Sig{Keylen: 1}
	(*unix.RawSockaddrInet4)(unsafe.Pointer(&sig.Addr)).Family = unix.AF_INET
	(*unix.RawSockaddrInet4)(unsafe.Pointer(&sig.Addr)).Addr = [4]byte{127, 0, 0, 1}
	return unix.SetsockoptTCPMD5Sig(fd, unix.IPPROTO_TCP, unix.TCP_MD5SIG, sig) == nil
}
