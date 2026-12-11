// The universal latency probe's sing-box half. ProbeLatency (instrument.go)
// dials through an ephemeral xray and so cannot measure the protocols xray
// cannot dial (anytls, tuic, hysteria v1). This probes those — and every node
// whose selected core is sing-box — through an ephemeral in-process SING-BOX
// outbound instead: sing-box dials every protocol we model. The manager
// routes each node to the matching probe by its selected core, so xray is used
// for the nodes selection routes to it (xhttp, or a core override such as a
// pinned hysteria2 node), exactly as the live data path does.

package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"runtime"
	"time"

	"github.com/sagernet/sing-box/adapter"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"

	"ironlink/daemon/internal/proxy"
)

// ProbeLatencySingBox measures one native node's latency through an EPHEMERAL
// in-process sing-box outbound. It builds JUST the node's outbound (no inbound,
// no TUN → constructing needs no root), starts the box, and times an
// established round trip dialled straight through the constructed outbound (no
// SOCKS hop, like ProbeLatency's core.Dial through xray).
//
// When tunExempt is set, the outbound carries routing_mark =
// AutoRedirectOutputMark so that, under an active auto_redirect TUN, the probe's
// own dials are exempt and measure the REAL path to the node rather than a
// re-captured loop back through the live session (the own-output fwmark
// CompileXrayClient stamps on the xray probe). The mark is set ONLY then: SO_MARK
// needs CAP_NET_ADMIN, so stamping it without an active TUN (no root) would fault
// every dial with EPERM — and with no TUN capturing traffic there is nothing to
// exempt. The caller passes tunExempt = "a live TUN session is up".
//
// The mark is also gated to Linux: auto_redirect (the fwmark mechanism it feeds)
// is a Linux-only sing-box feature, and sing-box v1.13 REJECTS `routing_mark` at
// outbound-init off-Linux ("'routing_mark' is only supported on Linux") rather
// than ignoring it — so off-Linux there is no fwmark to exempt from and setting
// it would break every probe (mirrors autoRedirectField's Linux gate in config.go).
//
// Off Linux the exemption is route.auto_detect_interface instead (set only when
// tunExempt): it binds the outbound's underlay dial to the physical default
// interface, escaping the live TUN the cross-OS way — the same bind sing-box
// applies to its own outbounds and the daemon's other dials get
// (dialmark_other.go), with no per-node route change.
//
// A domain server is resolved before the box is built, through the DNS
// settings (resolveNode: the live session's DNS router, else the DNS-only box
// built from the stored settings), and handed to the box as a hosts DNS server
// its outbound resolves the node with. The box keeps no DNS of its own — left
// alone it would ask the OS resolver — and the outbound still carries the
// domain, so whatever the protocol derives from it (a default SNI) is
// unchanged. A failed lookup fails the probe.
func ProbeLatencySingBox(ctx context.Context, p proxy.Profile, url string, tunExempt bool) (time.Duration, error) {
	return probeLatencySingBox(ctx, p, url, tunExempt, resolveNode)
}

// probeLatencySingBox is ProbeLatencySingBox with the node-domain resolver
// injected.
func probeLatencySingBox(ctx context.Context, p proxy.Profile, url string, tunExempt bool, resolve nodeResolver) (time.Duration, error) {
	cfg, err := singBoxProbeConfig(ctx, p, tunExempt, resolve)
	if err != nil {
		return 0, err
	}
	b, err := BuildBox(cfg, nil, nil)
	if err != nil {
		return 0, fmt.Errorf("build probe box: %w", err)
	}
	defer b.Close()
	if err := b.Start(); err != nil {
		return 0, fmt.Errorf("start probe box: %w", err)
	}
	outbound, ok := b.Outbound().Outbound("probe")
	if !ok {
		return 0, fmt.Errorf("probe outbound %q not constructed", "probe")
	}
	return probeThroughSingBox(ctx, outbound, url)
}

// probeNodeDNSTag tags the probe box's hosts DNS server carrying the node
// domain's addresses.
const probeNodeDNSTag = "node"

// singBoxProbeConfig compiles the probe box's config: the node's outbound, the
// TUN exemption when tunExempt, and for a domain server its addresses from
// resolve as a hosts DNS server (route.default_domain_resolver). The answer
// arrives filtered and ordered by the settings' strategy; the resolver's
// prefer_ipv6 / prefer_ipv4 follows its first address so the outbound dials
// in that order.
func singBoxProbeConfig(ctx context.Context, p proxy.Profile, tunExempt bool, resolve nodeResolver) ([]byte, error) {
	ob, err := p.SingBoxOutbound("probe")
	if err != nil {
		return nil, fmt.Errorf("compile probe outbound: %w", err)
	}
	if tunExempt && runtime.GOOS == "linux" {
		ob["routing_mark"] = AutoRedirectOutputMark
	}

	cfgMap := map[string]any{
		"log":       map[string]any{"disabled": true},
		"outbounds": []any{ob},
	}
	// Off Linux there is no routing_mark, so under a live TUN enable
	// auto_detect_interface: it binds the outbound's OWN dials (the underlay to
	// the node server) to the physical default interface — excluding the live TUN
	// exactly as sing-box keeps its own outbounds from looping. This is the
	// cross-OS analogue of the markControl interface-bind the doctor probes use,
	// so any node, a member of the session or not, probes the real path.
	route := map[string]any{}
	if tunExempt && runtime.GOOS != "linux" {
		route["auto_detect_interface"] = true
	}

	// A hosts server answers from memory: it opens no socket, so it needs no
	// TUN exemption of its own.
	if server, _ := ob["server"].(string); server != "" {
		if _, err := netip.ParseAddr(server); err != nil {
			addrs, err := nodeAddrs(ctx, resolve, server)
			if err != nil {
				return nil, err
			}
			strategy := "prefer_ipv4"
			if addrs[0].Is6() {
				strategy = "prefer_ipv6"
			}
			cfgMap["dns"] = map[string]any{"servers": []any{map[string]any{
				"type": "hosts", "tag": probeNodeDNSTag,
				"predefined": map[string]any{server: addrs},
			}}}
			route["default_domain_resolver"] = map[string]any{
				"server": probeNodeDNSTag, "strategy": strategy,
			}
		}
	}
	if len(route) > 0 {
		cfgMap["route"] = route
	}

	return json.Marshal(cfgMap)
}

// probeThroughSingBox times an established-tunnel round trip to url through a
// constructed sing-box outbound (warm-up then measure, like probeThroughXray):
// the first GET opens the tunnel, the second reuses the keep-alive connection
// and ITS round trip is the reported latency.
func probeThroughSingBox(ctx context.Context, ob adapter.Outbound, url string) (time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return ob.DialContext(ctx, N.NetworkTCP, M.ParseSocksaddr(addr))
		},
	}}
	defer client.CloseIdleConnections()

	var warmErr error
	for try := 0; try < warmupTries; try++ {
		if warmErr = probeGet(ctx, client, url); warmErr == nil {
			break
		}
		if ctx.Err() != nil {
			break
		}
	}
	if warmErr != nil {
		return 0, fmt.Errorf("warm-up: %w", warmErr)
	}
	start := time.Now()
	if err := probeGet(ctx, client, url); err != nil {
		return 0, fmt.Errorf("measure: %w", err)
	}
	return time.Since(start), nil
}
