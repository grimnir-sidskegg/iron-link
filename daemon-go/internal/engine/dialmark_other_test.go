//go:build !linux

package engine

import (
	"errors"
	"syscall"
	"testing"
)

// TestXrayControlBindsUDPForBothFamilies: xray hands a UDP socket to the
// controller with its listen address and, dual-stack, as "udp6"; the bind
// must cover IPv4 sends too, so both families are bound, one failure being
// tolerated. TCP binds by the dial's own network and address.
func TestXrayControlBindsUDPForBothFamilies(t *testing.T) {
	t.Cleanup(ClearTunBypass)
	var calls []string
	fail := map[string]bool{}
	SetTunBypass(func(network, address string, _ syscall.RawConn) error {
		calls = append(calls, network+"|"+address)
		if fail[network] {
			return errors.New("bind " + network)
		}
		return nil
	})

	if err := xrayControl("udp6", "0.0.0.0:0", nil); err != nil {
		t.Fatal(err)
	}
	if got := len(calls); got != 2 || calls[0] != "udp4|" || calls[1] != "udp6|" {
		t.Fatalf("udp binds = %q, want udp4 and udp6 with no address", calls)
	}

	calls, fail["udp6"] = nil, true
	if err := xrayControl("udp6", "0.0.0.0:0", nil); err != nil {
		t.Fatalf("one family failing must be tolerated: %v", err)
	}
	fail["udp4"] = true
	if err := xrayControl("udp4", "0.0.0.0:0", nil); err == nil {
		t.Fatal("both families failing must be an error")
	}

	calls = nil
	if err := xrayControl("tcp4", "203.0.113.10:443", nil); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || calls[0] != "tcp4|203.0.113.10:443" {
		t.Fatalf("tcp bind = %q, want the dial's own network and address", calls)
	}

	ClearTunBypass()
	calls = nil
	if err := xrayControl("udp6", "0.0.0.0:0", nil); err != nil || len(calls) != 0 {
		t.Fatalf("no TUN: want a no-op, got %v %q", err, calls)
	}
}
