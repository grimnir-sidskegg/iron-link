package main

import (
	"context"
	"net/http"
	"testing"
)

// BenchmarkSessionThroughput compares fetching the large body straight from
// the loopback target with fetching it through the session's SOCKS inbound,
// per member kind: through the xray bridge (sing-box -> bridge -> xray ->
// VLESS server) and through sing-box's native VLESS and Shadowsocks
// outbounds. Throughput is reported as MB/s; nothing is asserted.
//
//	go test -tags "with_gvisor,with_utls,with_clash_api,with_quic" \
//	  -run '^$' -bench BenchmarkSessionThroughput ./cmd/iron-link-daemon/
func BenchmarkSessionThroughput(b *testing.B) {
	const size = 8 << 20
	e := newStressEnv(b, size)
	e.activate(nodeXray)

	run := func(b *testing.B, c *http.Client) {
		b.SetBytes(size)
		for b.Loop() {
			if err := fetch(context.Background(), c, e.url("/big"), size); err != nil {
				b.Fatal(err)
			}
		}
	}

	b.Run("direct", func(b *testing.B) {
		tr := &http.Transport{DisableCompression: true}
		defer tr.CloseIdleConnections()
		run(b, &http.Client{Transport: tr})
	})
	for _, member := range []struct{ name, node string }{
		{"xray-bridge", nodeXray},
		{"sing-box-vless", nodeNative},
		{"sing-box-shadowsocks", nodeNativeSS},
	} {
		e.switchTo(member.node)
		b.Run(member.name, func(b *testing.B) {
			c, tr := e.client(0, true)
			defer tr.CloseIdleConnections()
			run(b, c)
		})
	}
}
