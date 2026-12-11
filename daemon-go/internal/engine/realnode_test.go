// The G2 real-node gate, no-root half: the COMPILED config for a REAL node
// carries live traffic. Needs a node, so it is env-gated (the link or link
// file format and the TestX/<node>/<core> subtest naming are in
// realnode_harness_test.go):
//
//	IRON_LINK_TEST_NODE_URL='vless://…' go test -tags '…' -run RealNode ./internal/engine/
//
// The TUN half of the gate (root, hijacks host traffic) is
// TestRuntimeRealNode204 in session_test.go.
package engine

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"testing"
	"time"

	xproxy "golang.org/x/net/proxy"

	"ironlink/daemon/internal/api"
	ilproxy "ironlink/daemon/internal/proxy"
)

// realNodeTag is the node id of the single-node plans the real-node tests
// compile.
const realNodeTag = "realnode"

// singleNodePlan is the session plan the daemon compiles when p is the only
// node and core dials it: a sing-box native member, or the xray-routed member
// hosted by the one xray instance.
func singleNodePlan(p ilproxy.Profile, core api.CoreType) SessionPlan {
	n := NamedNode{ID: realNodeTag, Name: p.DisplayName(), Profile: p}
	plan := SessionPlan{ActiveTag: realNodeTag}
	if core == api.CoreXray {
		plan.XrayNodes = []NamedNode{n}
	} else {
		plan.Natives = []NamedNode{n}
	}
	return plan
}

// startRealNodeSocks starts the no-root session for p on core (SOCKS inbound
// → selector → the node) and returns it with the inbound's port.
func startRealNodeSocks(t *testing.T, p ilproxy.Profile, core api.CoreType) (*Session, int) {
	t.Helper()
	port := freePort(t)
	sbCfg, xrayCfg, err := PlanSocksConfigs(singleNodePlan(p, core), "127.0.0.1", port)
	if err != nil {
		t.Fatalf("PlanSocksConfigs (%s): %v", core, err)
	}
	sess, err := Start(sbCfg, xrayCfg)
	if err != nil {
		t.Fatalf("Start (socks + real node via %s): %v", core, err)
	}
	t.Cleanup(func() { sess.Close() })
	return sess, port
}

// socksHTTPClient is an HTTP client dialing through the SOCKS inbound on port.
func socksHTTPClient(t *testing.T, port int, keepAlives bool) *http.Client {
	t.Helper()
	d, err := xproxy.SOCKS5("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), nil, xproxy.Direct)
	if err != nil {
		t.Fatalf("socks5 dialer: %v", err)
	}
	return &http.Client{
		Transport: &http.Transport{
			DialContext:       d.(xproxy.ContextDialer).DialContext,
			DisableKeepAlives: !keepAlives,
		},
		Timeout: 20 * time.Second,
	}
}

// TestRealNodeViaSocks drives the whole compiled data plane minus the TUN —
// share link → ParseURL → PlanSocksConfigs → sing-box SOCKS inbound → selector
// → the node's outbound (native, or core.Dial into xray) → THE REAL NODE →
// internet — and expects a 204, once per eligible core. No root; this is the
// half of the G2 gate runnable anywhere.
func TestRealNodeViaSocks(t *testing.T) {
	forEachRealNodeCore(t, func(t *testing.T, p ilproxy.Profile, core api.CoreType) {
		_, port := startRealNodeSocks(t, p, core)
		resp, err := socksHTTPClient(t, port, true).Get("https://www.gstatic.com/generate_204")
		if err != nil {
			t.Fatalf("204 probe through the real node via %s failed: %v", core, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent {
			t.Fatalf("want HTTP 204 through the real node via %s, got %d", core, resp.StatusCode)
		}
	})
}

// TestRealNodeUniversalLatency proves the UNIVERSAL latency probe against a
// real node of ANY protocol (anytls/hysteria2/tuic/hysteria/ss/vmess/trojan/
// vless), once per eligible core — the path a UI pin to that core takes:
// ProbeLatency for xray, ProbeLatencySingBox for sing-box. This is the
// end-to-end proof of ProbeLatencySingBox that the unit gate cannot give (no
// real node). No live TUN here, so the probe is unmarked.
func TestRealNodeUniversalLatency(t *testing.T) {
	forEachRealNodeCore(t, func(t *testing.T, p ilproxy.Profile, core api.CoreType) {
		ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
		defer cancel()
		var (
			d   time.Duration
			err error
		)
		if core == api.CoreXray {
			d, err = ProbeLatency(ctx, p, "realnode-uni", ProbeURL)
		} else {
			d, err = ProbeLatencySingBox(ctx, p, ProbeURL, false) // no live TUN in this gate → no fwmark
		}
		if err != nil {
			t.Fatalf("universal probe (%s, %s, via %s): %v", p.Kind(), p.ServerNetwork(), core, err)
		}
		t.Logf("%s node latency via %s: %v", p.Kind(), core, d)
		if d <= 0 {
			t.Errorf("latency = %v, want > 0", d)
		}
	})
}

// TestRealNodeViaSocksParallel is TestRealNodeViaSocks under a page-like load:
// 16 requests through the node at once. A single stream passes on transports
// whose multiplexing is broken (an xhttp client older than its server stalls
// exactly here while its 204 probe and latency stay green), so the gate has to
// open many streams together to mean anything.
func TestRealNodeViaSocksParallel(t *testing.T) {
	forEachRealNodeCore(t, func(t *testing.T, p ilproxy.Profile, core api.CoreType) {
		_, port := startRealNodeSocks(t, p, core)
		client := socksHTTPClient(t, port, false) // one TCP connection per request, like a browser burst
		const n = 16
		errs := make(chan error, n)
		for i := 0; i < n; i++ {
			go func() {
				resp, err := client.Get("https://www.gstatic.com/generate_204")
				if err != nil {
					errs <- err
					return
				}
				resp.Body.Close()
				if resp.StatusCode != http.StatusNoContent {
					errs <- fmt.Errorf("want HTTP 204, got %d", resp.StatusCode)
					return
				}
				errs <- nil
			}()
		}
		failed := 0
		var last error
		for i := 0; i < n; i++ {
			if err := <-errs; err != nil {
				failed++
				last = err
			}
		}
		if failed > 0 {
			t.Fatalf("%d/%d parallel requests through the real node via %s failed; last: %v", failed, n, core, last)
		}
	})
}
