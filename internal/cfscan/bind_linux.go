package cfscan

import "golang.org/x/sys/unix"

// bindToIface makes the socket leave by the named interface, whatever the
// routing table says. xray binds iface: targets the same way.
func bindToIface(fd int, name string) error { return unix.BindToDevice(fd, name) }
