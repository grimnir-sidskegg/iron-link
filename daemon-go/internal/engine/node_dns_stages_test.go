// The diagnosis stages and probes that dial a node themselves resolve its
// domain through the injected nodeResolver (resolveNode in the daemon), never
// through the OS resolver. The fakes answer for node.example.com, a name no
// resolver would map to the loopback listeners the tests dial.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"ironlink/daemon/internal/api"
	ilproxy "ironlink/daemon/internal/proxy"
)

const testNodeDomain = "node.example.com"

// fakeNodeResolver answers every lookup with addrs (or err) and records the
// domains it was asked for.
type fakeNodeResolver struct {
	addrs []netip.Addr
	err   error

	mu    sync.Mutex
	asked []string
}

func (f *fakeNodeResolver) resolve(_ context.Context, domain string) ([]netip.Addr, error) {
	f.mu.Lock()
	f.asked = append(f.asked, domain)
	f.mu.Unlock()
	return f.addrs, f.err
}

func (f *fakeNodeResolver) askedFor() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.asked...)
}

func loopbackResolver() *fakeNodeResolver {
	return &fakeNodeResolver{addrs: []netip.Addr{netip.MustParseAddr("127.0.0.1")}}
}

// acceptingListener counts the connections it accepts and closes them.
func acceptingListener(t *testing.T) (net.Listener, func() int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	var mu sync.Mutex
	n := 0
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			n++
			mu.Unlock()
			c.Close()
		}
	}()
	return ln, func() int {
		mu.Lock()
		defer mu.Unlock()
		return n
	}
}

func domainVless(port int) *ilproxy.VlessConfig {
	v := testVless(testReality(), ilproxy.Transport{Kind: ilproxy.TransportTCP}, "")
	v.Address = testNodeDomain
	v.Port = uint16(port)
	return v
}

func TestStageTCPDialsTheInjectedResolversAddress(t *testing.T) {
	ln, accepted := acceptingListener(t)
	fake := loopbackResolver()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, _ := stageTCP(ctx, testNodeDomain, uint16(ln.Addr().(*net.TCPAddr).Port), FamilyPolicy{}, testTCPDeps(fake.resolve))
	finishStage(&res)

	if !res.OK {
		t.Fatalf("tcp stage failed: %+v", res)
	}
	if got := fake.askedFor(); !reflect.DeepEqual(got, []string{testNodeDomain}) {
		t.Fatalf("resolver asked for %v, want [%s]", got, testNodeDomain)
	}
	deadline := time.Now().Add(2 * time.Second)
	for accepted() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if accepted() == 0 {
		t.Fatal("the stage did not connect to the resolved address")
	}
}

func TestStageTCPTriesResolvedAddressesInOrder(t *testing.T) {
	ln, _ := acceptingListener(t)
	port := ln.Addr().(*net.TCPAddr).Port
	// The listener is bound to 127.0.0.1 only, so the first address fails
	// (refused, or unroutable where 127.0.0.2 is not on lo) and the second
	// connects.
	fake := &fakeNodeResolver{addrs: []netip.Addr{
		netip.MustParseAddr("127.0.0.2"), netip.MustParseAddr("127.0.0.1"),
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, dialed, err := dialNodeTCP(ctx, fake.resolve, testNodeDomain, uint16(port), time.Second)
	if err != nil {
		t.Fatalf("dialNodeTCP: %v", err)
	}
	conn.Close()
	if want := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(port)); dialed != want {
		t.Fatalf("dialed %v, want %v", dialed, want)
	}
}

func TestStageTCPResolverErrorFailsTheStage(t *testing.T) {
	fake := &fakeNodeResolver{err: errors.New("resolve node node.example.com: server misbehaving")}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	d := diagnoseNode(ctx, domainVless(443), api.CoreXray, DiagnoseOptions{StubSuffix: "dns-fail"}, testDiagDeps(fake.resolve))
	if d.OK || d.FailedStage != StageTCP {
		t.Fatalf("a failed lookup must fail the tcp stage: %+v", d)
	}
	if d.Stages[3].Status != "skipped" {
		t.Fatalf("the proxy stage must not run after the tcp failure: %+v", d.Stages)
	}
	if got := d.Stages[1].Err; !strings.Contains(got, "server misbehaving") || !strings.Contains(got, testNodeDomain) {
		t.Fatalf("tcp stage error %q does not carry the lookup failure", got)
	}
}

func TestStageTCPEmptyAnswerFailsTheStage(t *testing.T) {
	fake := &fakeNodeResolver{}
	res, _ := stageTCP(context.Background(), testNodeDomain, 443, FamilyPolicy{}, testTCPDeps(fake.resolve))
	finishStage(&res)
	if res.OK || !strings.Contains(res.Err, "empty answer") {
		t.Fatalf("an empty answer must fail the stage: %+v", res)
	}
}

func TestStageTCPIPLiteralSkipsTheResolver(t *testing.T) {
	ln, _ := acceptingListener(t)
	v := domainVless(ln.Addr().(*net.TCPAddr).Port)
	v.Address = "127.0.0.1"
	fake := &fakeNodeResolver{err: errors.New("must not be asked")}
	if res, _ := stageTCP(context.Background(), v.Address, v.Port, FamilyPolicy{}, testTCPDeps(fake.resolve)); res.Status != "ok" {
		t.Fatalf("tcp stage failed: %+v", res)
	}
	if got := fake.askedFor(); len(got) != 0 {
		t.Fatalf("resolver asked for %v for an IP-literal node", got)
	}
}

func TestProbeCamouflageDialsTheInjectedResolversAddress(t *testing.T) {
	ln, _ := acceptingListener(t)
	port := ln.Addr().(*net.TCPAddr).Port
	fake := loopbackResolver()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r := probeCamouflage(ctx, domainVless(port), fake.resolve)

	if !r.TCPOK {
		t.Fatalf("camouflage TCP failed: %+v", r)
	}
	// The listener drops the connection, so TLS fails; only the dial is
	// under test.
	if r.TLSOK {
		t.Fatalf("TLS cannot succeed against a dropping listener: %+v", r)
	}
	want := fmt.Sprintf("%s:%d (127.0.0.1)", testNodeDomain, port)
	if r.Address != want {
		t.Fatalf("Address = %q, want %q", r.Address, want)
	}
	if got := fake.askedFor(); !reflect.DeepEqual(got, []string{testNodeDomain}) {
		t.Fatalf("resolver asked for %v, want [%s]", got, testNodeDomain)
	}
}

func TestProbeCamouflageResolverErrorFailsTCP(t *testing.T) {
	fake := &fakeNodeResolver{err: errors.New("resolve node node.example.com: i/o timeout")}
	r := probeCamouflage(context.Background(), domainVless(443), fake.resolve)
	if r.TCPOK || r.TLSOK {
		t.Fatalf("a failed lookup must fail the TCP stage: %+v", r)
	}
	if !strings.Contains(r.Err, "i/o timeout") {
		t.Fatalf("Err %q does not carry the lookup failure", r.Err)
	}
	if r.Address != testNodeDomain+":443" {
		t.Fatalf("Address = %q, want the bare server:port", r.Address)
	}
}

// probeConfig decodes singBoxProbeConfig's output.
func probeConfig(t *testing.T, p ilproxy.Profile, resolve nodeResolver) map[string]any {
	t.Helper()
	raw, err := singBoxProbeConfig(context.Background(), p, false, resolve)
	if err != nil {
		t.Fatalf("singBoxProbeConfig: %v", err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	// The config must be one sing-box accepts.
	b, err := BuildBox(raw, nil, nil)
	if err != nil {
		t.Fatalf("BuildBox: %v\n%s", err, raw)
	}
	b.Close()
	return cfg
}

func TestSingBoxProbeConfigCarriesTheInjectedResolversAddresses(t *testing.T) {
	ss := &ilproxy.ShadowsocksConfig{
		ServerName: "ss", Address: testNodeDomain, Port: 8388,
		Method: "aes-128-gcm", Password: "probe-test",
	}
	for _, tc := range []struct {
		name     string
		addrs    []string
		strategy string
	}{
		{"v4 first", []string{"203.0.113.7", "2001:db8::7"}, "prefer_ipv4"},
		{"v6 first", []string{"2001:db8::7", "203.0.113.7"}, "prefer_ipv6"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeNodeResolver{}
			for _, a := range tc.addrs {
				fake.addrs = append(fake.addrs, netip.MustParseAddr(a))
			}
			cfg := probeConfig(t, ss, fake.resolve)

			if got := fake.askedFor(); !reflect.DeepEqual(got, []string{testNodeDomain}) {
				t.Fatalf("resolver asked for %v, want [%s]", got, testNodeDomain)
			}
			ob := cfg["outbounds"].([]any)[0].(map[string]any)
			if ob["server"] != testNodeDomain {
				t.Fatalf("outbound server = %v, want the domain kept", ob["server"])
			}
			srv := cfg["dns"].(map[string]any)["servers"].([]any)[0].(map[string]any)
			if srv["type"] != "hosts" || srv["tag"] != probeNodeDNSTag {
				t.Fatalf("dns server = %v, want the hosts server", srv)
			}
			got := srv["predefined"].(map[string]any)[testNodeDomain]
			want := []any{tc.addrs[0], tc.addrs[1]}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("hosts entry = %v, want %v", got, want)
			}
			res := cfg["route"].(map[string]any)["default_domain_resolver"].(map[string]any)
			if res["server"] != probeNodeDNSTag || res["strategy"] != tc.strategy {
				t.Fatalf("default_domain_resolver = %v, want server %s strategy %s", res, probeNodeDNSTag, tc.strategy)
			}
		})
	}
}

func TestSingBoxProbeConfigIPLiteralSkipsTheResolver(t *testing.T) {
	ss := &ilproxy.ShadowsocksConfig{
		ServerName: "ss", Address: "203.0.113.7", Port: 8388,
		Method: "aes-128-gcm", Password: "probe-test",
	}
	fake := &fakeNodeResolver{err: errors.New("must not be asked")}
	cfg := probeConfig(t, ss, fake.resolve)
	if got := fake.askedFor(); len(got) != 0 {
		t.Fatalf("resolver asked for %v for an IP-literal node", got)
	}
	if _, ok := cfg["dns"]; ok {
		t.Fatalf("an IP-literal node needs no DNS block: %v", cfg["dns"])
	}
}

func TestSingBoxProbeResolverErrorFailsTheProbe(t *testing.T) {
	ss := &ilproxy.ShadowsocksConfig{
		ServerName: "ss", Address: testNodeDomain, Port: 8388,
		Method: "aes-128-gcm", Password: "probe-test",
	}
	fake := &fakeNodeResolver{err: errors.New("resolve node node.example.com: no such host")}
	_, err := probeLatencySingBox(context.Background(), ss, ProbeURL, false, fake.resolve)
	if err == nil || !strings.Contains(err.Error(), "no such host") {
		t.Fatalf("probe error = %v, want the lookup failure", err)
	}

	// Through the diagnosis: a sing-box-routed QUIC node runs the proxy stage
	// only, and the lookup failure is that stage's.
	hy2 := &ilproxy.Hysteria2Config{
		ServerName: "h2", Address: testNodeDomain, Port: 443, Password: "pw",
		SNI: "cdn.example.com", PinSHA256: hy2TestPin,
	}
	d := diagnoseNode(context.Background(), hy2, api.CoreSingBox, DiagnoseOptions{StubSuffix: "dns-fail"}, testDiagDeps(fake.resolve))
	if d.OK || d.FailedStage != StageProxy || !strings.Contains(d.Stages[3].Err, "no such host") {
		t.Fatalf("a failed lookup must fail the proxy stage: %+v", d)
	}
}

// TestSingBoxProbeDialsTheInjectedResolversAddress runs the whole probe: a
// shadowsocks node named by domain, the domain resolved only by the fake to a
// loopback shadowsocks server, the round trip reaching a local HTTP target.
func TestSingBoxProbeDialsTheInjectedResolversAddress(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer target.Close()

	port := freePort(t)
	srvCfg, err := json.Marshal(map[string]any{
		"log": map[string]any{"disabled": true},
		"inbounds": []any{map[string]any{
			"type": "shadowsocks", "tag": "ss-in", "listen": "127.0.0.1", "listen_port": port,
			"method": "aes-128-gcm", "password": "probe-test",
		}},
		"outbounds": []any{map[string]any{"type": "direct", "tag": "direct"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := BuildBox(srvCfg, nil, nil)
	if err != nil {
		t.Fatalf("build server box: %v", err)
	}
	defer srv.Close()
	if err := srv.Start(); err != nil {
		t.Fatalf("start server box: %v", err)
	}

	ss := &ilproxy.ShadowsocksConfig{
		ServerName: "ss", Address: testNodeDomain, Port: uint16(port),
		Method: "aes-128-gcm", Password: "probe-test",
	}
	fake := loopbackResolver()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := probeLatencySingBox(ctx, ss, target.URL, false, fake.resolve); err != nil {
		t.Fatalf("probe through the resolved node: %v", err)
	}
	if got := fake.askedFor(); !reflect.DeepEqual(got, []string{testNodeDomain}) {
		t.Fatalf("resolver asked for %v, want [%s]", got, testNodeDomain)
	}
}
