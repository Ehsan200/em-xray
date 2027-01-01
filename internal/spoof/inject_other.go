//go:build !linux

package spoof

import (
	"errors"
	"net"
	"syscall"
)

var errUnsupported = errors.New("a fake SNI can only be sent from Linux")

// Supported reports why fake SNIs can't be sent here, nil when they can.
func Supported() error { return errUnsupported }

func bindControl(string) func(network, address string, c syscall.RawConn) error { return nil }

func inject(*net.TCPConn, []byte, Route) error { return errUnsupported }
