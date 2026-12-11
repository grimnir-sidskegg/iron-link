// Unit tests of the diagnosis ladder's pure parts and seams: error
// classification, the error catalog, family filtering, the SNI verdict,
// stall detection and the headline verdict. Addresses are RFC 5737 /
// RFC 3849 documentation ranges; every dial is faked.
package engine

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"ironlink/daemon/internal/api"
	ilproxy "ironlink/daemon/internal/proxy"
)

// testTCPDeps: the injected resolver, both families routable, real
// (loopback) dials.
func testTCPDeps(resolve nodeResolver) tcpDeps {
	return tcpDeps{resolve: resolve, families: bothFamilies, dial: dialExempt}
}

func testDiagDeps(resolve nodeResolver) diagDeps {
	return diagDeps{resolveAll: resolve, resolve: resolve, families: bothFamilies, dial: dialExempt, tls: tlsHandshakeExempt}
}

func bothFamilies(context.Context) (bool, bool) { return true, true }

// fakeDial succeeds for the addresses in ok (counting each), fails others
// with err.
type fakeDial struct {
	ok    map[string]bool
	err   error
	flaky map[string]int // address -> how many dials to it fail after the first success
	calls map[string]int
	mu    sync.Mutex
}

func (f *fakeDial) dial(_ context.Context, a netip.AddrPort, _ time.Duration) (net.Conn, error) {
	key := a.String()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls == nil {
		f.calls = map[string]int{}
	}
	f.calls[key]++
	if !f.ok[key] {
		return nil, f.err
	}
	if f.calls[key] > 1 && f.flaky[key] > 0 {
		f.flaky[key]--
		return nil, fmt.Errorf("dial tcp %s: i/o timeout", key)
	}
	c1, c2 := net.Pipe()
	c2.Close()
	return c1, nil
}

func TestClassifyError(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{&net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}, "refused"},
		{&net.OpError{Op: "read", Err: os.NewSyscallError("read", syscall.ECONNRESET)}, "reset"},
		{&net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ENETUNREACH)}, "unreachable"},
		{&net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.EHOSTUNREACH)}, "unreachable"},
		{fmt.Errorf("dial: %w", context.DeadlineExceeded), "timeout"},
		{&net.OpError{Op: "dial", Err: os.ErrDeadlineExceeded}, "timeout"},
		{io.EOF, "eof"},
		{io.ErrUnexpectedEOF, "eof"},
		{tls.AlertError(40), "tls_alert"},
		{&net.DNSError{Err: "no such host", Name: "example.com"}, "dns"},
		{errors.New("dial tcp 198.51.100.7:443: connectex: No connection could be made because the target machine actively refused it."), "refused"},
		{errors.New("wsarecv: An existing connection was forcibly closed by the remote host."), "reset"},
		{errors.New("remote error: tls: handshake failure"), "tls_alert"},
		{errors.New("resolve node node.example.com: server misbehaving"), "dns"},
		{errors.New("something else entirely"), "other"},
	}
	for _, c := range cases {
		if got := classifyError(c.err); got != c.want {
			t.Errorf("classifyError(%v) = %q, want %q", c.err, got, c.want)
		}
	}
	if classifyError(nil) != "" {
		t.Error("nil error must classify as empty")
	}
}

func TestErrorCatalog(t *testing.T) {
	xray := errorContext{core: api.CoreXray, reality: true}
	sb := errorContext{core: api.CoreSingBox, reality: true}
	sbPlain := errorContext{core: api.CoreSingBox}
	xrayHy2 := errorContext{core: api.CoreXray, hysteria: true}
	cases := []struct {
		err  string
		ec   errorContext
		want string // catalog id, "" = no match
	}{
		{"infra/conf: vless without TLS or other encryption is prohibited unless the server address is a private IP or domain", xray, "xray_plain_public"},
		{"trojan without TLS is prohibited unless the server address is a private IP or domain", xray, "xray_plain_public"},
		{"warm-up: Get \"https://example.com\": REALITY: processed invalid connection", xray, "xray_reality_real_cert"},
		{"REALITY: received real certificate (potential MITM or redirection)", xray, "xray_reality_real_cert"},
		{"warm-up: reality verification failed", sb, "singbox_reality_gate"},
		{"connection upload handshake: io: read/write on closed pipe", sb, "singbox_reality_gate"},
		// The closed-pipe text means the REALITY gate only on sing-box +
		// REALITY; elsewhere it is not catalogued.
		{"io: read/write on closed pipe", sbPlain, ""},
		{"authentication failed, status code: 404", sbPlain, "hysteria_auth"},
		{"auth failed code 404", xray, "hysteria_auth"},
		{`warm-up: Get "https://www.example.com/generate_204": io: read/write on closed pipe`, xrayHy2, "xray_hysteria_closed"},
		{"peer cert is unrecognized (against pinnedPeerCertSha256)", xray, "cert_pin_mismatch"},
		{"tls: failed to verify certificate: x509: certificate signed by unknown authority", sbPlain, "cert_verify"},
		{"read tcp 198.51.100.7:443: connection reset by peer", xray, "reset"},
		{"dial tcp 198.51.100.7:443: i/o timeout", xray, "timeout"},
		{"warm-up: context deadline exceeded", xray, "timeout"},
		{"timeout: no recent network activity", sbPlain, "timeout"},
		{"warm-up: unexpected EOF", xray, "eof"},
		{"resolve node node.example.com: no such host", xray, "dns"},
		{"completely unknown failure", xray, ""},
	}
	for _, c := range cases {
		p := matchCatalog(c.err, c.ec)
		got := ""
		if p != nil {
			got = p.id
			if p.hint == "" {
				t.Errorf("%s: empty hint", p.id)
			}
		}
		if got != c.want {
			t.Errorf("matchCatalog(%q, %+v) = %q, want %q", c.err, c.ec, got, c.want)
		}
	}
}

func TestNodeFamilyPolicy(t *testing.T) {
	p := NodeFamilyPolicy("v4", "prefer_ipv6") // ip_version pins ipv4_only
	if p.NoIPv4 != "" || !strings.Contains(p.NoIPv6, "ip_version v4") || p.PreferIPv6 {
		t.Errorf("v4: %+v", p)
	}
	p = NodeFamilyPolicy("both", "ipv6_only")
	if p.NoIPv6 != "" || !strings.Contains(p.NoIPv4, "dns strategy ipv6_only") || !p.PreferIPv6 {
		t.Errorf("ipv6_only: %+v", p)
	}
	p = NodeFamilyPolicy("both", "prefer_ipv6")
	if p.NoIPv4 != "" || p.NoIPv6 != "" || !p.PreferIPv6 {
		t.Errorf("prefer_ipv6: %+v", p)
	}
	if p := NodeFamilyPolicy("both", ""); p != (FamilyPolicy{}) {
		t.Errorf("default: %+v", p)
	}
}

var (
	v6addr  = netip.MustParseAddr("2001:db8::1")
	v4addrA = netip.MustParseAddr("198.51.100.7")
	v4addrB = netip.MustParseAddr("203.0.113.9")
)

func staticResolver(addrs ...netip.Addr) nodeResolver {
	return func(context.Context, string) ([]netip.Addr, error) { return addrs, nil }
}

// TestStageTCPTriesEveryAddress: every address is attempted (a failure
// after the winner is still recorded), the winner is the first in order
// that connects and its time is the stage's.
func TestStageTCPTriesEveryAddress(t *testing.T) {
	f := &fakeDial{ok: map[string]bool{"[2001:db8::1]:443": true}, err: errors.New("dial tcp: connect: connection refused")}
	res, win := stageTCP(context.Background(), "node.example.com", 443, FamilyPolicy{},
		tcpDeps{resolve: staticResolver(v6addr, v4addrA), families: bothFamilies, dial: f.dial})
	if res.Status != "ok" || win.String() != "[2001:db8::1]:443" {
		t.Fatalf("status %s winner %v: %+v", res.Status, win, res)
	}
	if len(res.Attempts) != 2 || res.Attempts[0].Status != "ok" || res.Attempts[0].Family != "ipv6" ||
		res.Attempts[1].Status != "fail" || res.Attempts[1].ErrKind != "refused" || res.Attempts[1].Family != "ipv4" {
		t.Fatalf("attempts: %+v", res.Attempts)
	}
	if res.Metrics["successes"] != 5 || res.Metrics["tries"] != 5 {
		t.Fatalf("metrics: %+v", res.Metrics)
	}
}

// TestStageTCPFailBeforeWinnerWarns: the session's first address fails, so
// it pays a fallback delay — a warning that suggests the other family.
func TestStageTCPFailBeforeWinnerWarns(t *testing.T) {
	f := &fakeDial{ok: map[string]bool{"198.51.100.7:443": true}, err: errors.New("i/o timeout")}
	res, win := stageTCP(context.Background(), "node.example.com", 443, FamilyPolicy{PreferIPv6: true},
		tcpDeps{resolve: staticResolver(v6addr, v4addrA), families: bothFamilies, dial: f.dial})
	if res.Status != "warn" || win.Addr() != v4addrA || !strings.Contains(res.Hint, "Prefer IPv4") {
		t.Fatalf("%+v", res)
	}
}

// TestStageTCPPartialRepeatsWarn: the winner answers only some of the
// repeated connects — per-flow blocking.
func TestStageTCPPartialRepeatsWarn(t *testing.T) {
	f := &fakeDial{ok: map[string]bool{"198.51.100.7:443": true}, flaky: map[string]int{"198.51.100.7:443": 2}}
	res, _ := stageTCP(context.Background(), "198.51.100.7", 443, FamilyPolicy{},
		tcpDeps{resolve: staticResolver(), families: bothFamilies, dial: f.dial})
	if res.Status != "warn" || res.Metrics["successes"] != 3 || res.Metrics["tries"] != 5 || !strings.Contains(res.Hint, "per-flow") {
		t.Fatalf("%+v", res)
	}
}

// TestStageTCPFamilyFiltering: a family the settings exclude is skipped
// for a domain node (with the settings note), a family the device cannot
// route is skipped for any node, and a node left with nothing to dial fails
// with a hint naming why.
func TestStageTCPFamilyFiltering(t *testing.T) {
	f := &fakeDial{ok: map[string]bool{"198.51.100.7:443": true, "203.0.113.9:443": true, "[2001:db8::1]:443": true}}
	policy := NodeFamilyPolicy("v4", "")
	res, win := stageTCP(context.Background(), "node.example.com", 443, policy,
		tcpDeps{resolve: staticResolver(v6addr, v4addrA, v4addrB), families: bothFamilies, dial: f.dial})
	if res.Status != "ok" || win.Addr() != v4addrA {
		t.Fatalf("%+v", res)
	}
	if a := res.Attempts[0]; a.Status != "skipped" || !strings.Contains(a.Note, "IPv6 disabled in settings") || a.DurationMs != 0 {
		t.Fatalf("v6 attempt: %+v", a)
	}
	if f.calls["[2001:db8::1]:443"] != 0 {
		t.Fatal("a skipped address must not be dialed")
	}

	// A literal v6 node ignores the settings (the session dials it as is)…
	res, _ = stageTCP(context.Background(), "2001:db8::1", 443, policy,
		tcpDeps{resolve: staticResolver(), families: bothFamilies, dial: f.dial})
	if res.Status != "ok" {
		t.Fatalf("literal v6 under ip_version v4: %+v", res)
	}
	// …but not the device: no v6 route → skipped, nothing left → fail.
	noV6 := func(context.Context) (bool, bool) { return true, false }
	res, _ = stageTCP(context.Background(), "2001:db8::1", 443, FamilyPolicy{},
		tcpDeps{resolve: staticResolver(), families: noV6, dial: f.dial})
	if res.Status != "fail" || res.Attempts[0].Status != "skipped" || !strings.Contains(res.Attempts[0].Note, "no IPv6 route") ||
		!strings.Contains(res.Hint, "no IPv6 connectivity") {
		t.Fatalf("v6-only node on a v4-only device: %+v", res)
	}
	// A domain with only v6 addresses under ip_version v4.
	res, _ = stageTCP(context.Background(), "node.example.com", 443, policy,
		tcpDeps{resolve: staticResolver(v6addr), families: bothFamilies, dial: f.dial})
	if res.Status != "fail" || !strings.Contains(res.Hint, "settings exclude IPv6") {
		t.Fatalf("v6-only domain under ip_version v4: %+v", res)
	}
}

func TestDeviceFamiliesNeverExcludesBoth(t *testing.T) {
	// Whatever this host has, the probe must not report both families
	// unroutable (that would skip every address).
	v4, v6 := deviceFamilies(context.Background())
	if !v4 && !v6 {
		t.Fatal("deviceFamilies reported no family")
	}
}

func TestTLSVariants(t *testing.T) {
	vs := tlsVariants("cdn.example.com", []string{"example.org", "CDN.example.com", " ", "example.org"})
	var labels []string
	for _, v := range vs {
		labels = append(labels, v.label())
	}
	if got := strings.Join(labels, ","); got != "sni=cdn.example.com,no SNI,sni=example.org" {
		t.Fatalf("variants: %s", got)
	}
	if vs := tlsVariants("", nil); len(vs) != 1 || vs[0].label() != "no SNI" {
		t.Fatalf("no node SNI: %+v", vs)
	}
}

// fakeTLS passes the handshakes whose SNI is in pass.
func fakeTLS(pass ...string) tlsHandshakeFunc {
	return func(_ context.Context, _ netip.AddrPort, sni string) (string, error) {
		for _, p := range pass {
			if p == sni {
				return "subject." + sni, nil
			}
		}
		return "", errors.New("read tcp: connection reset by peer")
	}
}

func TestStageTLSVerdicts(t *testing.T) {
	addr := netip.MustParseAddrPort("198.51.100.7:443")
	controls := []string{"example.org"}

	ok := stageTLS(context.Background(), addr, "cdn.example.com", controls, fakeTLS("cdn.example.com", "", "example.org"))
	if ok.Status != "ok" || !strings.Contains(ok.Detail, "subject.cdn.example.com") || len(ok.Attempts) != 3 {
		t.Fatalf("node SNI passes: %+v", ok)
	}

	filtered := stageTLS(context.Background(), addr, "cdn.example.com", controls, fakeTLS("", "example.org"))
	if filtered.Status != "fail" || filtered.Err == "" ||
		!strings.Contains(filtered.Hint, "filters this node's SNI cdn.example.com; example.org passes") {
		t.Fatalf("node SNI filtered, control passes: %+v", filtered)
	}
	if filtered.Attempts[0].ErrKind != "reset" {
		t.Fatalf("attempt kind: %+v", filtered.Attempts[0])
	}

	noSNIOnly := stageTLS(context.Background(), addr, "cdn.example.com", nil, fakeTLS(""))
	if noSNIOnly.Status != "fail" || !strings.Contains(noSNIOnly.Hint, "a handshake without SNI passes") {
		t.Fatalf("only the SNI-less handshake passes: %+v", noSNIOnly)
	}

	blocked := stageTLS(context.Background(), addr, "cdn.example.com", controls, fakeTLS())
	if blocked.Status != "warn" || !strings.Contains(blocked.Hint, "regardless of SNI") {
		t.Fatalf("everything fails: %+v", blocked)
	}
}

// TestStageTLSRealHandshake runs the production handshake against a local
// TLS server: SNI or not, the handshake completes without verification.
func TestStageTLSRealHandshake(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	addr := netip.MustParseAddrPort(srv.Listener.Addr().String())
	res := stageTLS(context.Background(), addr, "example.com", nil, tlsHandshakeExempt)
	if res.Status != "ok" || res.Attempts[1].Status != "ok" {
		t.Fatalf("%+v", res)
	}
}

// withBulkTimings shortens the stall detection for a test.
func withBulkTimings(t *testing.T, stall, budget time.Duration) {
	t.Helper()
	os, ob := bulkStallTimeout, bulkBudget
	bulkStallTimeout, bulkBudget = stall, budget
	t.Cleanup(func() { bulkStallTimeout, bulkBudget = os, ob })
}

// TestBulkDetectsTheSixteenKBFreeze: a server that sends ~16 KB and then
// goes silent (no FIN, no RST) is a stall in the freeze window.
func TestBulkDetectsTheSixteenKBFreeze(t *testing.T) {
	withBulkTimings(t, 300*time.Millisecond, 5*time.Second)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "524288")
		w.Write(make([]byte, 16*1024))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()

	res := stageBulk(context.Background(), srv.Client(), srv.URL, errorContext{})
	if res.Status != "fail" || res.Metrics["stalled_at"] != 16*1024 || res.Metrics["bytes"] != 16*1024 ||
		res.Metrics["target_bytes"] != 524288 || !strings.Contains(res.Hint, "16 KB freeze") {
		t.Fatalf("%+v", res)
	}
}

func TestBulkStallOutsideFreezeWindow(t *testing.T) {
	withBulkTimings(t, 300*time.Millisecond, 5*time.Second)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(make([]byte, 100*1024))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	res := stageBulk(context.Background(), srv.Client(), srv.URL, errorContext{})
	if res.Status != "fail" || res.Metrics["stalled_at"] != 100*1024 || strings.Contains(res.Hint, "16 KB") {
		t.Fatalf("%+v", res)
	}

	// No response at all is a stall at 0.
	silent := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer silent.Close()
	res = stageBulk(context.Background(), silent.Client(), silent.URL, errorContext{})
	if res.Status != "fail" || res.Metrics["stalled_at"] != 0 {
		t.Fatalf("silent server: %+v", res)
	}
}

func TestBulkSlowButProgressingIsAWarning(t *testing.T) {
	withBulkTimings(t, 400*time.Millisecond, 700*time.Millisecond)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for {
			if _, err := w.Write(make([]byte, 1024)); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
	}))
	defer srv.Close()
	res := stageBulk(context.Background(), srv.Client(), srv.URL, errorContext{})
	if res.Status != "warn" || res.Metrics["bytes"] == 0 {
		t.Fatalf("%+v", res)
	}
	if _, stalled := res.Metrics["stalled_at"]; stalled {
		t.Fatalf("a progressing transfer is not a stall: %+v", res)
	}
}

func TestBulkHTTPErrorIsAWarning(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	res := stageBulk(context.Background(), srv.Client(), srv.URL, errorContext{})
	if res.Status != "warn" || !strings.Contains(res.Detail, "HTTP 403") {
		t.Fatalf("%+v", res)
	}
}

func TestDiagnosisVerdict(t *testing.T) {
	d := finishDiagnosis(Diagnosis{Stages: []StageResult{
		{Stage: StageConfig, Status: "ok"},
		{Stage: StageTCP, Status: "ok"},
		{Stage: StageTLS, Status: "skipped"},
		{Stage: StageProxy, Status: "ok", DurationMs: 120},
		{Stage: StageBulk, Status: "ok", Metrics: map[string]int64{"bytes_per_sec": 3 << 20}},
	}})
	if !d.OK || d.Verdict != "Node works: 120 ms, 3.00 MB/s" {
		t.Fatalf("%+v", d)
	}

	d = finishDiagnosis(Diagnosis{Stages: []StageResult{
		{Stage: StageConfig, Status: "ok"},
		{Stage: StageTCP, Status: "warn", Hint: "2 of 5 connects failed: the path drops some flows. Expect stalls."},
		{Stage: StageTLS, Status: "fail", Err: "reset", Hint: "The network filters this node's SNI cdn.example.com; example.org passes. Use another node."},
		{Stage: StageProxy, Status: "ok", DurationMs: 120},
		{Stage: StageBulk, Status: "ok"},
	}})
	if d.OK || d.FailedStage != StageTLS ||
		d.Verdict != "TLS blocked (tls): The network filters this node's SNI cdn.example.com; example.org passes." {
		t.Fatalf("%+v", d)
	}
	// A passing stage carries neither a hint nor an error; ok follows status.
	d = finishDiagnosis(Diagnosis{Stages: []StageResult{
		{Stage: StageConfig, Status: "ok", Hint: "stale", Err: "stale"},
		{Stage: StageTCP, Status: "warn", Hint: "2 of 5 connects failed: the path drops some flows. Expect stalls."},
	}})
	if s := d.Stages[0]; s.Hint != "" || s.Err != "" || !s.OK || !d.Stages[1].OK || !d.OK {
		t.Fatalf("%+v", d)
	}
	if d.Verdict != "Node works with problems (tcp): 2 of 5 connects failed: the path drops some flows." {
		t.Fatalf("%q", d.Verdict)
	}
}

// TestDiagnoseGatingWithFakes: tls fails but does not gate proxy; tcp
// failure skips tls, proxy and bulk with reasons.
func TestDiagnoseGatingWithFakes(t *testing.T) {
	v := testVless(testReality(), ilproxy.Transport{Kind: ilproxy.TransportTCP}, "")
	v.Address = "198.51.100.7"
	deps := diagDeps{
		resolveAll: staticResolver(), resolve: staticResolver(), families: bothFamilies,
		dial: (&fakeDial{err: errors.New("dial tcp 198.51.100.7:443: i/o timeout")}).dial,
		tls:  fakeTLS(),
	}
	d := diagnoseNode(context.Background(), v, api.CoreXray, DiagnoseOptions{StubSuffix: "gate"}, deps)
	assertStatuses(t, d, "ok", "fail", "skipped", "skipped", "skipped")
	for _, s := range d.Stages[2:] {
		if s.Detail != "the tcp stage failed" || s.DurationMs != 0 {
			t.Fatalf("skip reason: %+v", s)
		}
	}
	if d.Stages[1].Attempts[0].ErrKind != "timeout" {
		t.Fatalf("attempt: %+v", d.Stages[1].Attempts)
	}
}
