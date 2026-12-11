//go:build !linux

package engine

import (
	"errors"
	"strings"
	"syscall"
)

// markControl off Linux pins the dial to the active session's physical default
// interface (bypassControl → sing-box's AutoDetectInterfaceFunc), so a probe
// dial under a live TUN egresses the REAL network instead of being recaptured
// by auto_route. There is no fwmark here (SO_MARK is Linux-only), and interface
// binding is exactly how sing-box keeps its own outbounds off its TUN. When no
// TUN session is up the holder is nil and this is a no-op (the dial is already
// direct). See dialmark.go (tunBypass / SetTunBypass).
func markControl(network, address string, c syscall.RawConn) error {
	return bypassControl(network, address, c)
}

// xrayControl is the TUN exemption every xray socket gets (registered as an
// xray dialer controller, xray_conns.go). TCP sockets bind like any other
// dial. A UDP socket reaches the controller from ListenPacket with its LISTEN
// address (0.0.0.0:0) and, on a dual-stack host, as an AF_INET6 "udp6" socket
// that also sends to IPv4 destinations — binding by that network alone would
// set only the IPv6 option and leave IPv4 sends unbound. So a UDP socket is
// bound for both families; one of the two failing (an IPv6-disabled
// interface, an AF_INET socket) is expected.
func xrayControl(network, address string, c syscall.RawConn) error {
	b := tunBypass.Load()
	if b == nil {
		return nil
	}
	if !strings.HasPrefix(network, "udp") {
		return b.bind(network, address, c)
	}
	err4 := b.bind("udp4", "", c)
	err6 := b.bind("udp6", "", c)
	if err4 != nil && err6 != nil {
		return errors.Join(err4, err6)
	}
	return nil
}
