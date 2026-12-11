//go:build !darwin

package engine

import "net/netip"

// systemDNS is a no-op off macOS: Linux policy routing and Windows' TUN
// routes already carry LAN-resolver queries into the TUN, where hijack-dns
// answers them.
type systemDNS struct{}

func attachSystemDNS([]netip.Addr) (*systemDNS, error) { return nil, nil }

func (*systemDNS) detach() {}
