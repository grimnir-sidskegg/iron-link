package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	M "github.com/sagernet/sing/common/metadata"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/transport/internet"

	"ironlink/daemon/internal/logs"
)

// testDNS is a loopback DNS server: A → 127.0.0.1, AAAA → ::1 (empty when
// the family is switched off), every question recorded.
type testDNS struct {
	port int

	mu        sync.Mutex
	questions []string // "name/A", "name/AAAA"
	noAAAA    bool
}

func serveTestDNS(t *testing.T) *testDNS {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	d := &testDNS{port: pc.LocalAddr().(*net.UDPAddr).Port}
	go func() {
		buf := make([]byte, 1500)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			q := buf[:n]
			if n < 12 {
				continue
			}
			end := 12 // header, then QNAME labels, QTYPE, QCLASS
			var labels []string
			for end < n && q[end] != 0 {
				l := int(q[end])
				if end+1+l > n {
					break
				}
				labels = append(labels, string(q[end+1:end+1+l]))
				end += l + 1
			}
			end += 5
			if end > n {
				continue
			}
			qtype := uint16(q[end-4])<<8 | uint16(q[end-3])
			name := strings.Join(labels, ".")
			d.mu.Lock()
			typ := fmt.Sprintf("TYPE%d", qtype)
			switch qtype {
			case 1:
				typ = "A"
			case 28:
				typ = "AAAA"
			}
			d.questions = append(d.questions, name+"/"+typ)
			noAAAA := d.noAAAA
			d.mu.Unlock()

			resp := append([]byte{}, q[:end]...)
			resp[2], resp[3] = 0x81, 0x80 // response, recursion available
			resp[6], resp[7] = 0, 0
			resp[8], resp[9] = 0, 0
			resp[10], resp[11] = 0, 0 // no additional records
			switch {
			case qtype == 1:
				resp[7] = 1
				resp = append(resp, 0xc0, 12, 0, 1, 0, 1, 0, 0, 0, 1, 0, 4, 127, 0, 0, 1)
			case qtype == 28 && !noAAAA:
				resp[7] = 1
				resp = append(resp, 0xc0, 12, 0, 28, 0, 1, 0, 0, 0, 1, 0, 16)
				resp = append(resp, net.IPv6loopback...)
			}
			pc.WriteTo(resp, addr)
		}
	}()
	return d
}

func (d *testDNS) asked() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.questions...)
}

// useSettingsDNS points the idle node resolver at d with the given strategy
// and IP version, as the daemon's settings source would, and restores the
// previous state at cleanup.
func useSettingsDNS(t *testing.T, d *testDNS, strategy, ipVersion string) {
	t.Helper()
	dnsServerPortForTest = d.port
	SetNodeDNSSource(func() (Tunables, error) {
		return Tunables{
			IPVersion:   ipVersion,
			DNSStrategy: strategy,
			DNS:         []DNSUpstream{{Type: "udp", Address: "127.0.0.1"}},
		}, nil
	})
	t.Cleanup(func() {
		SetNodeDNSSource(nil)
		dnsServerPortForTest = 0
	})
}

// recordXrayControls appends a test controller to xray's controller list for
// the test's duration and returns the recorded "network address" calls.
func recordXrayControls(t *testing.T) func() []string {
	t.Helper()
	var mu sync.Mutex
	var calls []string
	internet.ControllersLock.Lock()
	saved := internet.Controllers
	internet.Controllers = append(append([]func(string, string, syscall.RawConn) error(nil), saved...),
		func(network, address string, _ syscall.RawConn) error {
			mu.Lock()
			calls = append(calls, network+" "+address)
			mu.Unlock()
			return nil
		})
	internet.ControllersLock.Unlock()
	t.Cleanup(func() {
		internet.ControllersLock.Lock()
		internet.Controllers = saved
		internet.ControllersLock.Unlock()
	})
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), calls...)
	}
}

// serveHTTPOK answers every request on a loopback listener with 200.
func serveHTTPOK(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				// Hold the connection until the client closes it: closing
				// right after the reply sometimes loses it over xray's ws
				// transport (seen with IP-literal nodes on the baseline too).
				defer c.Close()
				c.Read(make([]byte, 4096))
				io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n")
				io.Copy(io.Discard, c)
			}()
		}
	}()
	return ln
}

// serveXrayNode starts a loopback vless server with the given stream settings
// and returns its port.
func serveXrayNode(t *testing.T, stream string) int {
	t.Helper()
	port := freeTCPPort(t)
	srv, err := BuildXray([]byte(fmt.Sprintf(`{"log":{"loglevel":"none"},
		"inbounds":[{"listen":"127.0.0.1","port":%d,"protocol":"vless",
			"settings":{"clients":[{"id":%q}],"decryption":"none"},"streamSettings":%s}],
		"outbounds":[{"protocol":"freedom","settings":{"finalRules":[{"action":"allow"}]}}]}`,
		port, teardownUUID, stream)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	return port
}

// fetchThrough does one HTTP request to target through the backend's node.
func fetchThrough(be Backend, target string) error {
	c, err := be.DialContext(context.Background(), singleNodeTag, "tcp", M.ParseSocksaddr(target))
	if err != nil {
		return err
	}
	defer c.Close()
	if _, err := io.WriteString(c, "GET / HTTP/1.1\r\nHost: test\r\n\r\n"); err != nil {
		return err
	}
	head := make([]byte, 12)
	if err := withinTimeout(5*time.Second, func() error {
		_, err := io.ReadFull(c, head)
		return err
	}); err != nil {
		return err
	}
	if !strings.HasPrefix(string(head), "HTTP/1.1 200") {
		return fmt.Errorf("unexpected reply %q", head)
	}
	return nil
}

// TestXrayNodeDomainResolvesThroughSettingsDNS: a domain node compiled by
// CompileXrayClient (no xray resolver) resolves through the DNS from the
// settings, for every TCP-family transport; every socket xray opens passes
// the TUN-exemption controller, and none of them is a DNS query (xray asks
// no resolver of its own — 1.1.1.1 / 8.8.8.8 or any other).
func TestXrayNodeDomainResolvesThroughSettingsDNS(t *testing.T) {
	dns := serveTestDNS(t)
	useSettingsDNS(t, dns, "prefer_ipv4", "v4")
	web := serveHTTPOK(t)
	calls := recordXrayControls(t)

	transports := []struct {
		name, server, query string
	}{
		{"tcp", `{"network":"tcp"}`, "type=tcp"},
		{"ws", `{"network":"ws","wsSettings":{"path":"/w"}}`, "type=ws&path=%2Fw"},
		{"grpc", `{"network":"grpc","grpcSettings":{"serviceName":"g"}}`, "type=grpc&serviceName=g"},
		{"xhttp", `{"network":"xhttp","xhttpSettings":{"path":"/x"}}`, "type=xhttp&path=%2Fx"},
	}
	for _, tc := range transports {
		t.Run(tc.name, func(t *testing.T) {
			port := serveXrayNode(t, tc.server)
			// A reserved .test name: xray refuses plain VLESS to a public
			// server, and these local test nodes speak plain VLESS.
			domain := tc.name + ".node.test"
			link := fmt.Sprintf("vless://%s@%s:%d?%s&security=none&encryption=none#n", teardownUUID, domain, port, tc.query)
			be := newXrayBackend(buildTestXrayClient(t, link, "@il-test-noderes-"+tc.name))
			defer be.Close()
			before := len(calls())

			if err := fetchThrough(be, web.Addr().String()); err != nil {
				t.Fatalf("fetch through the %s node: %v", tc.name, err)
			}

			var asked bool
			for _, q := range dns.asked() {
				asked = asked || strings.HasPrefix(q, domain+"/")
			}
			if !asked {
				t.Errorf("the settings DNS was never asked for %s (asked: %v)", domain, dns.asked())
			}
			got := calls()[before:]
			node := fmt.Sprintf("127.0.0.1:%d", port)
			var sawNode bool
			for _, c := range got {
				sawNode = sawNode || strings.HasSuffix(c, " "+node)
				if strings.HasPrefix(c, "udp") || strings.HasSuffix(c, ":53") || strings.HasSuffix(c, ":853") {
					t.Errorf("xray opened a DNS-like socket of its own: %q", c)
				}
			}
			if !sawNode {
				t.Errorf("the dial to the resolved node %s did not pass the controller: %q", node, got)
			}
		})
	}
}

// TestResolveNodeHonoursStrategy: the settings' strategy, with ip_version
// binding it, decides which families are asked and their order.
func TestResolveNodeHonoursStrategy(t *testing.T) {
	v4, v6 := netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("::1")
	for _, tc := range []struct {
		strategy, ipVersion string
		want                []netip.Addr
	}{
		{"prefer_ipv4", "both", []netip.Addr{v4, v6}},
		{"prefer_ipv6", "both", []netip.Addr{v6, v4}},
		{"ipv4_only", "both", []netip.Addr{v4}},
		{"ipv6_only", "both", []netip.Addr{v6}},
		{"prefer_ipv6", "v4", []netip.Addr{v4}}, // a v4-only TUN pins ipv4_only
		{"prefer_ipv4", "v6", []netip.Addr{v6}}, // a v6-only TUN pins ipv6_only
	} {
		t.Run(tc.strategy+"/"+tc.ipVersion, func(t *testing.T) {
			dns := serveTestDNS(t)
			useSettingsDNS(t, dns, tc.strategy, tc.ipVersion)
			got, err := resolveNode(context.Background(), "strategy.example.com")
			if err != nil {
				t.Fatal(err)
			}
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Errorf("resolveNode = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestResolveNodeFollowsSettingsChange: the idle resolver reads the settings
// at each lookup, so a changed server list applies without a restart.
func TestResolveNodeFollowsSettingsChange(t *testing.T) {
	first, second := serveTestDNS(t), serveTestDNS(t)
	useSettingsDNS(t, first, "ipv4_only", "both")
	if _, err := resolveNode(context.Background(), "one.example.com"); err != nil {
		t.Fatal(err)
	}
	useSettingsDNS(t, second, "ipv4_only", "both")
	if _, err := resolveNode(context.Background(), "two.example.com"); err != nil {
		t.Fatal(err)
	}
	if got := first.asked(); len(got) != 1 || got[0] != "one.example.com/A" {
		t.Errorf("first server asked %v, want only one.example.com/A", got)
	}
	if got := second.asked(); len(got) != 1 || got[0] != "two.example.com/A" {
		t.Errorf("second server asked %v, want only two.example.com/A", got)
	}
}

// TestResolveNodeWithoutSettingsFailsLoudly: no session and no settings
// source — the lookup fails naming the domain, and the failure is logged; it
// never falls back to a built-in or OS resolver.
func TestResolveNodeWithoutSettingsFailsLoudly(t *testing.T) {
	SetNodeDNSSource(nil)
	lg, err := logs.New(logs.Options{Level: logs.LevelDebug})
	if err != nil {
		t.Fatal(err)
	}
	prev := coreLogger.Swap(lg)
	t.Cleanup(func() { coreLogger.Store(prev) })

	_, err = resolveNode(context.Background(), "nodns.example.com")
	if !errors.Is(err, errNoNodeDNS) || !strings.Contains(err.Error(), "nodns.example.com") {
		t.Fatalf("resolveNode = %v, want errNoNodeDNS naming the domain", err)
	}
	var logged bool
	for _, e := range lg.History(100) {
		logged = logged || (e.Level == logs.LevelWarn && strings.Contains(e.Message, "nodns.example.com"))
	}
	if !logged {
		t.Error("the failed node lookup was not logged")
	}
}

// TestSessionResolvesNodeThroughItsOwnDNS: while a session runs, a node
// domain resolves through the session box's default_domain_resolver, not
// through the idle settings resolver; after Close the idle one answers again.
func TestSessionResolvesNodeThroughItsOwnDNS(t *testing.T) {
	sessDNS, idleDNSSrv := serveTestDNS(t), serveTestDNS(t)
	useSettingsDNS(t, idleDNSSrv, "ipv4_only", "both")

	sbCfg := fmt.Sprintf(`{"log":{"level":"panic"},
		"dns":{"strategy":"ipv4_only","servers":[{"tag":"sess","type":"udp","server":"127.0.0.1","server_port":%d}]},
		"inbounds":[{"type":"socks","tag":"socks-in","listen":"127.0.0.1","listen_port":%d}],
		"outbounds":[{"type":"direct","tag":"direct"}],
		"route":{"default_domain_resolver":"sess","final":"direct"}}`, sessDNS.port, freeTCPPort(t))
	xrayCfg := `{"log":{"loglevel":"none"},
		"inbounds":[{"listen":"@il-test-sessdns","protocol":"socks","settings":{"udp":false}}],
		"outbounds":[{"protocol":"freedom","tag":"direct"}]}`
	sess, err := Start([]byte(sbCfg), []byte(xrayCfg))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resolveNode(context.Background(), "in-session.example.com"); err != nil {
		t.Fatal(err)
	}
	if err := sess.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveNode(context.Background(), "after-session.example.com"); err != nil {
		t.Fatal(err)
	}
	if got := sessDNS.asked(); len(got) != 1 || got[0] != "in-session.example.com/A" {
		t.Errorf("session DNS asked %v, want only in-session.example.com/A", got)
	}
	if got := idleDNSSrv.asked(); len(got) != 1 || got[0] != "after-session.example.com/A" {
		t.Errorf("settings DNS asked %v, want only after-session.example.com/A", got)
	}
}

// TestPublishSessionResolverRetiresIdleBox: publishing a session's resolver
// closes the DNS-only idle box, and a lookup that had already decided on the
// idle path gets the session's resolver instead of building a new idle box
// (whose sockets would carry no TUN exemption). A resolver whose box is
// closing refuses lookups.
func TestPublishSessionResolverRetiresIdleBox(t *testing.T) {
	dns := serveTestDNS(t)
	useSettingsDNS(t, dns, "ipv4_only", "both")
	if _, err := resolveNode(context.Background(), "idle.example.com"); err != nil {
		t.Fatal(err)
	}
	idleDNS.mu.Lock()
	built := idleDNS.box != nil
	idleDNS.mu.Unlock()
	if !built {
		t.Fatal("no idle box after an idle lookup")
	}

	sess := &boxResolver{}
	sess.running.Store(true)
	publishSessionResolver(sess)
	t.Cleanup(func() { withdrawSessionResolver(sess) })
	idleDNS.mu.Lock()
	still := idleDNS.box != nil
	idleDNS.mu.Unlock()
	if still {
		t.Error("the idle box survived the session's start")
	}
	if r, err := idleResolver(); err != nil || r != sess {
		t.Errorf("idleResolver during a session = %p, %v; want the session's resolver", r, err)
	}
	idleDNS.mu.Lock()
	rebuilt := idleDNS.box != nil
	idleDNS.mu.Unlock()
	if rebuilt {
		t.Error("an idle box was built while a session runs")
	}

	sess.running.Store(false)
	if _, err := sess.lookup(context.Background(), "x.example.com"); !errors.Is(err, errBoxDNSNotRunning) {
		t.Errorf("lookup on a closing session box = %v, want errBoxDNSNotRunning", err)
	}
	withdrawSessionResolver(sess)
	if sessionResolver.Load() != nil {
		t.Error("the session resolver was not withdrawn")
	}
}

// TestXrayDialRefusedWithoutDefaultInterface: under a TUN bypass whose monitor
// knows no default interface, an xray dial is refused rather than opened
// unbound (xray ignores a controller error, so the socket would loop).
func TestXrayDialRefusedWithoutDefaultInterface(t *testing.T) {
	t.Cleanup(ClearTunBypass)
	setTunBypass(func(string, string, syscall.RawConn) error { return nil }, func() bool { return false })
	_, err := lifetimeDialer{inner: &internet.DefaultSystemDialer{}}.Dial(context.Background(), nil,
		xnet.TCPDestination(xnet.ParseAddress("127.0.0.1"), 9), nil)
	if !errors.Is(err, errNoDefaultInterface) {
		t.Fatalf("dial = %v, want errNoDefaultInterface", err)
	}
}

// TestXrayInterfaceUpdatedClosesConnsOnce: a default-interface change closes
// the instance's open sockets — and the instance-less ones — once per reset
// round (sing-box calls every member outbound back to back); the instance
// keeps working.
func TestXrayInterfaceUpdatedClosesConnsOnce(t *testing.T) {
	dns := serveTestDNS(t)
	useSettingsDNS(t, dns, "ipv4_only", "both")
	web := serveHTTPOK(t)
	port := serveXrayNode(t, `{"network":"tcp"}`)
	link := fmt.Sprintf("vless://%s@127.0.0.1:%d?type=tcp&security=none&encryption=none#n", teardownUUID, port)
	be := newXrayBackend(buildTestXrayClient(t, link, "@il-test-ifreset"))
	defer be.Close()

	held, err := be.DialContext(context.Background(), singleNodeTag, "tcp", M.ParseSocksaddr(web.Addr().String()))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	io.WriteString(held, "GET / HTTP/1.1\r\nHost: test\r\n\r\n")
	head := make([]byte, 12)
	if err := withinTimeout(5*time.Second, func() error { _, err := io.ReadFull(held, head); return err }); err != nil {
		t.Fatal(err)
	}
	tracker := be.inst.GetFeature((*xrayConnTracker)(nil)).(*xrayConnTracker)
	open := func() int { tracker.mu.Lock(); defer tracker.mu.Unlock(); return len(tracker.conns) }
	if open() == 0 {
		t.Fatal("no tracked socket for the open connection")
	}

	// A socket dialed with no owning instance (xray's gRPC transport) is
	// reset as well.
	unownedA, unownedB := net.Pipe()
	defer unownedB.Close()
	unownedConns.add(unownedA)

	round := context.Background()
	be.InterfaceUpdated(round)
	if n := open(); n != 0 {
		t.Fatalf("%d tracked sockets after the interface update, want 0", n)
	}
	// The client side of the held connection ends: its node socket was closed.
	if err := withinTimeout(3*time.Second, func() error {
		_, err := io.Copy(io.Discard, held)
		return err
	}); errors.Is(err, errStillRunning) {
		t.Error("the held connection is still open after the interface update")
	}
	if _, err := unownedB.Write([]byte{1}); err == nil {
		t.Error("the unowned socket is still open after the interface update")
	}
	if err := fetchThrough(be, web.Addr().String()); err != nil {
		t.Fatalf("the instance does not redial after the reset: %v", err)
	}
	if open() == 0 {
		t.Fatal("the redial was not tracked")
	}
	be.InterfaceUpdated(round) // same round, another member: no second reset
	if open() == 0 {
		t.Error("a repeated call of the same reset round closed the new sockets")
	}
	// A new round (its own context) right after resets again: a quick
	// A→B→C change must not keep sockets on B.
	be.InterfaceUpdated(context.WithValue(context.Background(), struct{}{}, 2))
	if n := open(); n != 0 {
		t.Errorf("%d tracked sockets after a second round, want 0", n)
	}
}
