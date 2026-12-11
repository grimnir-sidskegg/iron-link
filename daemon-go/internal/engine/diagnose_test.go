// Staged-diagnosis verification (no root). The stages are exercised against
// reachable / unreachable endpoints so the ATTRIBUTION is what's asserted —
// which stage owns the failure — not raw latencies.
package engine

import (
	"context"
	"encoding/base64"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	xcore "github.com/xtls/xray-core/core"

	"ironlink/daemon/internal/api"
	ilproxy "ironlink/daemon/internal/proxy"
)

// TestDiagnoseTCPStageFailsForDeadEndpoint: a closed local port (connection
// refused, deterministic) fails the first stage, and the proxy stage does not
// run.
func TestDiagnoseTCPStageFailsForDeadEndpoint(t *testing.T) {
	closedPort := freePort(t) // freePort closes its listener → connect is refused

	v := testVless(testReality(),
		ilproxy.Transport{Kind: ilproxy.TransportXhttp, Xhttp: &ilproxy.XhttpParams{}}, "")
	v.Address = "127.0.0.1"
	v.Port = uint16(closedPort)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	d := DiagnoseNode(ctx, v, api.CoreXray, DiagnoseOptions{StubSuffix: "dead"})

	if d.OK || d.FailedStage != StageTCP {
		t.Fatalf("a refused endpoint must fail at tcp: %+v", d)
	}
	// config passes (the node is well-formed), then the tcp stage runs and
	// fails; everything downstream is skipped.
	assertStatuses(t, d, "ok", "fail", "skipped", "skipped", "skipped")
	tcp := d.Stages[1]
	if tcp.Err == "" || len(tcp.Attempts) != 1 || tcp.Attempts[0].ErrKind != "refused" || tcp.Hint == "" {
		t.Fatalf("the tcp stage must fail with a classified attempt and a hint: %+v", tcp)
	}
	if d.Core != api.CoreXray || !strings.HasPrefix(d.Verdict, "Server unreachable (tcp)") {
		t.Fatalf("core / verdict: %q %q", d.Core, d.Verdict)
	}
}

// assertStatuses checks the ladder's stage order and statuses (config, tcp,
// tls, proxy, bulk).
func assertStatuses(t *testing.T, d Diagnosis, want ...string) {
	t.Helper()
	order := []Stage{StageConfig, StageTCP, StageTLS, StageProxy, StageBulk}
	if len(d.Stages) != len(want) {
		t.Fatalf("want %d stages, got %+v", len(want), d.Stages)
	}
	for i, s := range d.Stages {
		if s.Stage != order[i] || s.Status != want[i] {
			t.Fatalf("stage %d: got %s/%s, want %s/%s; stages %+v", i, s.Stage, s.Status, order[i], want[i], d.Stages)
		}
		if s.OK != (s.Status == "ok" || s.Status == "warn") {
			t.Fatalf("stage %s: ok=%v does not follow status %s", s.Stage, s.OK, s.Status)
		}
	}
}

// TestDiagnoseProxyStageFailsWhenTCPOkButNotAProxy: point the node at a plain
// TCP server (reachable — tcp passes) that is NOT a VLESS/Reality server, so
// the tunnel cannot open → the proxy stage owns the failure, response never
// runs.
func TestDiagnoseProxyStageFailsWhenTCPOkButNotAProxy(t *testing.T) {
	// A bare TCP listener that accepts then drops — TCP connects, the VLESS
	// handshake gets nothing back.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	_, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)

	v := testVless(testReality(),
		ilproxy.Transport{Kind: ilproxy.TransportTCP}, "")
	v.Address = "127.0.0.1"
	v.Port = uint16(port)

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	d := DiagnoseNode(ctx, v, api.CoreXray, DiagnoseOptions{StubSuffix: "noproxy"})

	if d.OK {
		t.Fatalf("a non-proxy endpoint must not pass: %+v", d)
	}
	if d.FailedStage != StageProxy {
		t.Fatalf("tcp-ok-but-not-a-proxy must fail at proxy, got %q: %+v", d.FailedStage, d.Stages)
	}
	// config ok, tcp ok (5/5 connects), tls warn (the listener speaks no TLS
	// whatever the SNI — not gating), proxy fail, bulk skipped.
	assertStatuses(t, d, "ok", "ok", "warn", "fail", "skipped")
	if m := d.Stages[1].Metrics; m["successes"] != 5 || m["tries"] != 5 {
		t.Fatalf("tcp metrics: %+v", m)
	}
	if d.Stages[3].Hint == "" {
		t.Fatalf("the proxy failure needs a hint: %+v", d.Stages[3])
	}
}

// TestDiagnoseAllStagesOKThroughSelfDescribingNode is the no-root proxy-stage
// SUCCESS path: a tiny in-process VLESS server (xray) IS the node, so the
// ephemeral diagnosis instance completes the real VLESS handshake and the
// tunnel carries the HTTP round trip to a local target — all three stages
// pass. This pins the success staging without a remote node (the real-node
// path is the env-gated runtime diagnosis).
func TestDiagnoseAllStagesOKThroughSelfDescribingNode(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bulk" {
			w.Header().Set("Content-Length", "262144")
			w.Write(make([]byte, 262144))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer target.Close()

	node, vlessPort := startLocalVlessServer(t)
	defer node.Close()

	v := &ilproxy.VlessConfig{
		ServerName: "local-node", UUID: localVlessUUID, Address: "127.0.0.1", Port: uint16(vlessPort),
		Encryption: "none",
		Security:   ilproxy.Security{Kind: ilproxy.SecurityNone},
		Transport:  ilproxy.Transport{Kind: ilproxy.TransportTCP},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	d := DiagnoseNode(ctx, v, api.CoreXray, DiagnoseOptions{StubSuffix: "ok", URL: target.URL, BulkURL: target.URL + "/bulk"})

	if !d.OK || d.FailedStage != "" {
		t.Fatalf("all stages should pass through a real local node: %+v", d)
	}
	// A plain node has no TLS layer: tls is skipped, everything else passes.
	assertStatuses(t, d, "ok", "ok", "skipped", "ok", "ok")
	bulk := d.Stages[4]
	if bulk.Metrics["bytes"] != 262144 || bulk.Metrics["target_bytes"] != 262144 || bulk.Metrics["bytes_per_sec"] <= 0 {
		t.Fatalf("bulk metrics: %+v", bulk.Metrics)
	}
	if _, stalled := bulk.Metrics["stalled_at"]; stalled {
		t.Fatalf("a complete download must not report a stall: %+v", bulk.Metrics)
	}
	if !strings.HasPrefix(d.Verdict, "Node works: ") {
		t.Fatalf("verdict: %q", d.Verdict)
	}
}

const localVlessUUID = "88f2c0dc-a8e3-49f4-89b9-b3b54f1cad3a"

// startLocalVlessServer builds an xray instance with a plain VLESS inbound
// (no TLS) on a free port and a freedom outbound — a real proxy the diagnosis
// can complete a handshake against. Returns the instance and its port. xray
// 26.7+ blackholes private targets behind a vless inbound by default, so the
// node explicitly allows loopback — the diagnosis target is a local httptest
// server.
func startLocalVlessServer(t *testing.T) (*xcore.Instance, int) {
	t.Helper()
	port := freePort(t)
	inst, err := BuildXray([]byte(`{
      "log": {"loglevel":"warning"},
      "inbounds": [{
        "listen": "127.0.0.1", "port": ` + strconv.Itoa(port) + `,
        "protocol": "vless",
        "settings": {"clients": [{"id": "` + localVlessUUID + `"}], "decryption": "none"}
      }],
      "outbounds": [{"protocol": "freedom", "tag": "direct",
        "settings": {"finalRules": [{"action": "allow", "ip": ["127.0.0.0/8"]}]}}]
    }`))
	if err != nil {
		t.Fatalf("build local vless server: %v", err)
	}
	return inst, port
}

// TestDiagnoseSkipsTCPStageForQUIC: a QUIC node (ServerNetwork "udp") has no TCP
// front, so its diagnosis runs ONLY the proxy stage — the QUIC tunnel round trip
// — because TCP-connecting a UDP port would falsely report it unreachable. The
// node is dead, so the proxy stage fails; what's asserted is the STAGE STRUCTURE:
// no tcp stage ran. The native proxy stage routes through sing-box (its dial
// plumbing is pinned by TestSingBoxProbeMechanism).
func TestDiagnoseSkipsTCPStageForQUIC(t *testing.T) {
	h := &ilproxy.Hysteria2Config{
		ServerName: "hy2", Address: "203.0.113.40", Port: 443, Password: "pw", SNI: "cdn.example.com",
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	d := DiagnoseNode(ctx, h, api.CoreSingBox, DiagnoseOptions{StubSuffix: "quic"})

	// The point: a UDP node never runs the tcp (or tls) stage —
	// TCP-connecting a UDP port would lie. It fails downstream — config (no
	// with_quic) or proxy (dead node) — but never at tcp.
	for _, s := range d.Stages {
		if (s.Stage == StageTCP || s.Stage == StageTLS) && s.Status != "skipped" {
			t.Fatalf("a QUIC node must NOT run the %s stage: %+v", s.Stage, d.Stages)
		}
	}
	if d.OK || d.FailedStage == StageTCP {
		t.Fatalf("the dead QUIC node must not pass, nor fail at tcp: %+v", d)
	}
}

// TestDiagnoseConfigStageCatchesBadSSKey: a Shadowsocks 2022 node whose PSK is
// the wrong length never dials — the config stage names the key problem (the
// core's own validation) instead of a vague downstream network failure. This is
// the "is the key the right size / method valid" check.
func TestDiagnoseConfigStageCatchesBadSSKey(t *testing.T) {
	// 2022-blake3-aes-256-gcm requires a 32-byte PSK; hand it 28 bytes.
	badKey := url.QueryEscape(base64.StdEncoding.EncodeToString(make([]byte, 28)))
	link := "ss://2022-blake3-aes-256-gcm:" + badKey + "@203.0.113.50:8388#bad"
	p, err := ilproxy.ParseURL(link)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	d := DiagnoseNode(ctx, p, api.CoreSingBox, DiagnoseOptions{StubSuffix: "badss"})

	if d.OK || d.FailedStage != StageConfig {
		t.Fatalf("a wrong-length SS key must fail at config, got %+v", d)
	}
	assertStatuses(t, d, "fail", "skipped", "skipped", "skipped", "skipped")
	if !strings.Contains(d.Stages[0].Err, "key") {
		t.Fatalf("config stage should name the key problem, got %+v", d.Stages)
	}
}

// A failed tls stage is only a warning once the proxy stage passed: the core's
// own handshake got through, so the node is usable and the diagnosis is OK.
func TestDiagnoseTLSFailureDowngradedWhenProxyPasses(t *testing.T) {
	stages := []StageResult{
		{Stage: StageConfig, Status: api.StageStatusOK},
		{Stage: StageTCP, Status: api.StageStatusOK},
		{Stage: StageTLS, Status: api.StageStatusFail, Err: "connection reset by peer", Hint: "The network filters this node's SNI."},
		{Stage: StageProxy, Status: api.StageStatusOK},
	}
	downgradeTLSFailure(stages)
	d := finishDiagnosis(Diagnosis{Stages: stages})
	if !d.OK || d.FailedStage != "" {
		t.Fatalf("diagnosis OK=%v failed=%q, want OK", d.OK, d.FailedStage)
	}
	tls := d.Stages[2]
	if tls.Status != api.StageStatusWarn || !tls.OK || tls.Err != "" {
		t.Fatalf("tls stage = %+v, want an ok warning without error", tls)
	}
	if !strings.Contains(tls.Hint, "tunnel's own handshake passed") {
		t.Fatalf("tls hint %q does not explain the downgrade", tls.Hint)
	}
}
