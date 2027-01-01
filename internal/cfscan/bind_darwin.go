package cfscan

import (
	"net"

	"golang.org/x/sys/unix"
)

// bindToIface makes the socket leave by the named interface.
func bindToIface(fd int, name string) error {
	ifc, err := net.InterfaceByName(name)
	if err != nil {
		return err
	}
	return unix.SetsockoptInt(fd, unix.IPPROTO_IP, unix.IP_BOUND_IF, ifc.Index)
}
