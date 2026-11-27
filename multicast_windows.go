package main

import (
	"net"
	"syscall"
)

func configureMulticast(conn *net.UDPConn, ip net.IP) error {
	raw, err := conn.SyscallConn()
	if err != nil {
		return err
	}
	var optionErr error
	err = raw.Control(func(fd uintptr) {
		optionErr = syscall.SetsockoptInt(syscall.Handle(fd), syscall.IPPROTO_IP, syscall.IP_MULTICAST_TTL, 1)
		if optionErr == nil && ip != nil {
			var address [4]byte
			copy(address[:], ip.To4())
			optionErr = syscall.SetsockoptInet4Addr(syscall.Handle(fd), syscall.IPPROTO_IP, syscall.IP_MULTICAST_IF, address)
		}
	})
	if err != nil {
		return err
	}
	return optionErr
}
