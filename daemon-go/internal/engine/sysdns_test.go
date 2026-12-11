package engine

import (
	"encoding/json"
	"net/netip"
	"slices"
	"testing"
)

func TestTunDNSAddrs(t *testing.T) {
	cfg := []byte(`{"inbounds":[
		{"type":"mixed","tag":"mixed-in"},
		{"type":"tun","tag":"tun-in","address":["172.18.0.1/30","fdfe:dcba:9876::1/126"]}]}`)
	want := []netip.Addr{netip.MustParseAddr("172.18.0.2"), netip.MustParseAddr("fdfe:dcba:9876::2")}
	if got := tunDNSAddrs(cfg); !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for name, c := range map[string]string{
		"no tun":     `{"inbounds":[{"type":"mixed"}]}`,
		"bad json":   `{`,
		"no peer":    `{"inbounds":[{"type":"tun","address":["172.18.0.1/32"]}]}`,
		"bad prefix": `{"inbounds":[{"type":"tun","address":["nope"]}]}`,
	} {
		if got := tunDNSAddrs([]byte(c)); len(got) != 0 {
			t.Errorf("%s: got %v, want none", name, got)
		}
	}
}

// The plan's real TUN config yields the in-TUN peer for each family.
func TestTunDNSAddrsFromPlanAddresses(t *testing.T) {
	for _, ipv := range []string{"v4", "v6", "both"} {
		addrs := tunAddresses(ipv)
		cfg, err := json.Marshal(map[string]any{"inbounds": []any{map[string]any{"type": "tun", "address": addrs}}})
		if err != nil {
			t.Fatal(err)
		}
		got := tunDNSAddrs(cfg)
		if len(got) != len(addrs) {
			t.Fatalf("%s: got %v for %v", ipv, got, addrs)
		}
	}
}
