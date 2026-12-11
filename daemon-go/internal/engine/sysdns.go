package engine

import (
	"encoding/json"
	"net/netip"
)

// tunDNSAddrs returns the in-TUN resolver addresses for the system-DNS hook:
// the peer of each TUN inbound interface address (172.18.0.1/30 → 172.18.0.2).
// Any address routed into the TUN works — the immutable hijack-dns rule
// (route.go) answers port-53 traffic to every destination from the session's
// DNS — so the peer is just a stable, otherwise unused pick. nil when the
// config carries no TUN inbound.
func tunDNSAddrs(singBoxCfg []byte) []netip.Addr {
	var cfg struct {
		Inbounds []struct {
			Type    string   `json:"type"`
			Address []string `json:"address"`
		} `json:"inbounds"`
	}
	if json.Unmarshal(singBoxCfg, &cfg) != nil {
		return nil
	}
	var out []netip.Addr
	for _, in := range cfg.Inbounds {
		if in.Type != "tun" {
			continue
		}
		for _, a := range in.Address {
			p, err := netip.ParsePrefix(a)
			if err != nil {
				continue
			}
			if peer := p.Addr().Next(); peer.IsValid() && p.Contains(peer) {
				out = append(out, peer)
			}
		}
	}
	return out
}
