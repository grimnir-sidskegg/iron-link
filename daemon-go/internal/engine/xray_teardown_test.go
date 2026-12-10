package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	M "github.com/sagernet/sing/common/metadata"
	xnet "github.com/xtls/xray-core/common/net"
	xcore "github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/transport/internet"

	ilproxy "ironlink/daemon/internal/proxy"
)

const teardownUUID = "b831381d-6324-4d53-ad4f-8cda48b30811"

func buildTestXrayClient(t *testing.T, link, stub string) *xcore.Instance {
	t.Helper()
	p, err := ilproxy.ParseURL(link)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := CompileXrayClient(p, stub)
	if err != nil {
		t.Fatal(err)
	}
	inst, err := BuildXray(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return inst
}

// blockingDialer stands in for a connect to a node that never answers: it
// returns only when the dial context ends.
type blockingDialer struct{}

func (blockingDialer) Dial(ctx context.Context, _ xnet.Address, _ xnet.Destination, _ *internet.SocketConfig) (net.Conn, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(30 * time.Second):
		return nil, errors.New("blockingDialer: dial was never cancelled")
	}
}

func (blockingDialer) DestIpAddress() net.IP { return nil }

// TestXrayCloseCancelsPendingDials: a connect still in flight when its
// instance closes ends at Close — not at xray's 16 s dial timeout, which the
// xhttp requests otherwise run into because they detach their context — and
// a dial after Close is refused. A dial whose context carries no tracked
// instance is left alone.
func TestXrayCloseCancelsPendingDials(t *testing.T) {
	inst := buildTestXrayClient(t, "vless://"+teardownUUID+"@203.0.113.10:443?type=tcp&security=none#n", "@iron-link-test-pending-dial")
	d := lifetimeDialer{inner: blockingDialer{}}
	dest := xnet.TCPDestination(xnet.ParseAddress("203.0.113.10"), 443)
	// The xhttp shape: the dial context is detached from any cancellation but
	// still carries the instance.
	ctx := context.WithoutCancel(context.WithValue(context.Background(), xcore.XrayKey(1), inst))

	done := make(chan error, 1)
	go func() {
		_, err := d.Dial(ctx, nil, dest, nil)
		done <- err
	}()
	time.Sleep(100 * time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("dial returned before Close: %v", err)
	default:
	}
	inst.Close()
	select {
	case err := <-done:
		if !errors.Is(err, errXrayClosed) {
			t.Fatalf("pending dial error = %v, want errXrayClosed", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pending dial still running 2 s after Close")
	}
	if _, err := d.Dial(ctx, nil, dest, nil); !errors.Is(err, errXrayClosed) {
		t.Fatalf("dial after Close: err = %v, want errXrayClosed", err)
	}

	untracked, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := d.Dial(untracked, nil, dest, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("untracked dial: err = %v, want the inner dialer's own result", err)
	}
}

// TestXrayCloseEndsStalledXhttpHandshakes: an xhttp+REALITY node whose server
// accepts TCP and then says nothing. The handshakes run on a detached
// context with no deadline, so they used to keep their sockets and
// goroutines after Close indefinitely. Close must now close every one.
func TestXrayCloseEndsStalledXhttpHandshakes(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 64)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted <- c
		}
	}()

	link := "vless://" + teardownUUID + "@" + ln.Addr().String() +
		"?security=reality&sni=www.example.com&pbk=AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA&sid=ab&fp=chrome&type=xhttp&path=%2Fx#n"
	be := newXrayBackend(buildTestXrayClient(t, link, "@iron-link-test-stalled"))
	// One connection: concurrent failures of requests sharing an xhttp client
	// race on its unsynchronized closed flag (splithttp/client.go), upstream.
	c, err := be.DialContext(context.Background(), singleNodeTag, "tcp", M.ParseSocksaddrHostPort("example.com", 80))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	go c.Write([]byte("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n"))

	var server []net.Conn
	select {
	case c := <-accepted:
		server = append(server, c)
	case <-time.After(5 * time.Second):
		t.Fatal("the client never connected to the stalled server")
	}
	time.Sleep(200 * time.Millisecond) // let any further connects land
drain:
	for {
		select {
		case c := <-accepted:
			server = append(server, c)
		default:
			break drain
		}
	}

	if err := be.Close(); err != nil {
		t.Fatal(err)
	}
	for i, c := range server {
		c.SetReadDeadline(time.Now().Add(2 * time.Second))
		// EOF or a reset both mean the client side is gone; only a
		// timeout means it is still open.
		var ne net.Error
		if _, err := io.Copy(io.Discard, c); errors.As(err, &ne) && ne.Timeout() {
			t.Errorf("server conn %d/%d still open 2 s after Close", i+1, len(server))
		}
		c.Close()
	}
}

// TestXrayRestartAfterClose: the fast stop→start cycle. An instance with a
// connection in flight through a working node is closed and a new one
// with the same stub socket name is built at once: the old connection is
// cut, and the new instance carries traffic normally.
func TestXrayRestartAfterClose(t *testing.T) {
	web := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hold" {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		io.WriteString(w, "ok")
	})}
	webLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go web.Serve(webLn)
	defer web.Close()

	srvPort := freeTCPPort(t)
	server, err := BuildXray([]byte(fmt.Sprintf(`{
		"log": {"loglevel": "none"},
		"inbounds": [{"listen": "127.0.0.1", "port": %d, "protocol": "vless",
			"settings": {"clients": [{"id": %q}], "decryption": "none"},
			"streamSettings": {"network": "tcp"}}],
		"outbounds": [{"protocol": "freedom", "settings": {"finalRules": [{"action": "allow"}]}}]
	}`, srvPort, teardownUUID)))
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	link := fmt.Sprintf("vless://%s@127.0.0.1:%d?type=tcp&security=none&encryption=none#n", teardownUUID, srvPort)
	const stub = "@iron-link-test-restart"

	target := M.ParseSocksaddr(webLn.Addr().String())

	first := newXrayBackend(buildTestXrayClient(t, link, stub))
	held, err := first.DialContext(context.Background(), singleNodeTag, "tcp", target)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if _, err := io.WriteString(held, "GET /hold HTTP/1.1\r\nHost: test\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	head := make([]byte, 12)
	if err := withinTimeout(5*time.Second, func() error {
		_, err := io.ReadFull(held, head)
		return err
	}); err != nil || !strings.HasPrefix(string(head), "HTTP/1.1 200") {
		t.Fatalf("held request through the first instance: %q, %v", head, err)
	}

	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second := newXrayBackend(buildTestXrayClient(t, link, stub))
	defer second.Close()

	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return second.DialContext(ctx, singleNodeTag, "tcp", target)
		},
	}}
	resp, err := client.Get("http://test/")
	if err != nil {
		t.Fatalf("request through the restarted instance: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "ok" {
		t.Fatalf("restarted instance body = %q, want ok", body)
	}

	// The in-memory xray conn ignores read deadlines, hence withinTimeout.
	if err := withinTimeout(2*time.Second, func() error {
		_, err := io.Copy(io.Discard, held)
		return err
	}); errors.Is(err, errStillRunning) {
		t.Error("the first instance's connection is still open 2 s after Close")
	}
}

var errStillRunning = errors.New("still running")

// withinTimeout runs fn and returns its error, or errStillRunning when fn has
// not returned within d (fn is then left to finish on its own).
func withinTimeout(d time.Duration, fn func() error) error {
	done := make(chan error, 1)
	go func() { done <- fn() }()
	select {
	case err := <-done:
		return err
	case <-time.After(d):
		return errStillRunning
	}
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// serveDNSLoopback answers every A query with 127.0.0.1 (other types get an
// empty answer) and counts the queries.
func serveDNSLoopback(t *testing.T) (port int, queries *atomic.Int32) {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	queries = new(atomic.Int32)
	go func() {
		buf := make([]byte, 1500)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			q := buf[:n]
			end := 12 // header, then QNAME labels, QTYPE, QCLASS
			for end < n && q[end] != 0 {
				end += int(q[end]) + 1
			}
			end += 5
			if n < 12 || end > n {
				continue
			}
			queries.Add(1)
			resp := append([]byte{}, q[:end]...)
			resp[2], resp[3] = 0x81, 0x80       // response, recursion available
			resp[10], resp[11] = 0, 0           // no additional records
			if q[end-4] == 0 && q[end-3] == 1 { // QTYPE A
				resp[6], resp[7] = 0, 1
				resp = append(resp, 0xc0, 12, 0, 1, 0, 1, 0, 0, 0, 1, 0, 4, 127, 0, 0, 1)
			}
			pc.WriteTo(resp, addr)
		}
	}()
	return pc.LocalAddr().(*net.UDPAddr).Port, queries
}

// TestXrayDomainNodeResolvesAfterProbeClose: xray resolves a domain node
// through a process-wide dns client — the one of the instance built last. A
// latency probe built and closed while a session runs leaves that client
// pointing at the closed probe; its DNS queries must still go out, else the
// session's node lookups fail (and fall back to the OS resolver, which the
// TUN re-captures).
func TestXrayDomainNodeResolvesAfterProbeClose(t *testing.T) {
	dnsPort, queries := serveDNSLoopback(t)
	webLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer webLn.Close()
	go func() {
		for {
			c, err := webLn.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				c.Read(make([]byte, 4096))
				io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n")
			}()
		}
	}()

	srvPort := freeTCPPort(t)
	server, err := BuildXray([]byte(fmt.Sprintf(`{"log": {"loglevel": "none"},
		"inbounds": [{"listen": "127.0.0.1", "port": %d, "protocol": "vless",
			"settings": {"clients": [{"id": %q}], "decryption": "none"}, "streamSettings": {"network": "tcp"}}],
		"outbounds": [{"protocol": "freedom", "settings": {"finalRules": [{"action": "allow"}]}}]}`, srvPort, teardownUUID)))
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	// The compiled shape (dns tag, dns → direct rule, UseIP on the node) with
	// the resolver pointed at the loopback stub.
	clientCfg := func(stub string) []byte {
		return []byte(fmt.Sprintf(`{"log": {"loglevel": "none"},
			"dns": {"servers": [{"address": "127.0.0.1", "port": %d}], "queryStrategy": "UseIPv4", "tag": %q, "disableCache": true},
			"inbounds": [{"listen": %q, "protocol": "socks", "settings": {"udp": false}}],
			"outbounds": [{"protocol": "vless", "tag": "proxy",
				"settings": {"vnext": [{"address": "node.example.com", "port": %d, "users": [{"id": %q, "encryption": "none"}]}]},
				"streamSettings": {"network": "tcp", "sockopt": {"domainStrategy": "UseIP"}}},
				{"protocol": "freedom", "tag": "direct"}],
			"routing": {"rules": [{"inboundTag": [%q], "outboundTag": "direct"}]}}`,
			dnsPort, xrayDNSTag, stub, srvPort, teardownUUID, xrayDNSTag))
	}
	sessInst, err := BuildXray(clientCfg("@iron-link-test-dns-session"))
	if err != nil {
		t.Fatal(err)
	}
	sess := newXrayBackend(sessInst)
	defer sess.Close()
	fetch := func() error {
		c, err := sess.DialContext(context.Background(), singleNodeTag, "tcp", M.ParseSocksaddr(webLn.Addr().String()))
		if err != nil {
			return err
		}
		defer c.Close()
		if _, err := io.WriteString(c, "GET / HTTP/1.1\r\nHost: test\r\n\r\n"); err != nil {
			return err
		}
		head := make([]byte, 12)
		if err := withinTimeout(3*time.Second, func() error {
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
	if err := fetch(); err != nil {
		t.Fatalf("fetch before the probe: %v", err)
	}
	before := queries.Load()

	probe, err := BuildXray(clientCfg("@iron-link-test-dns-probe"))
	if err != nil {
		t.Fatal(err)
	}
	probe.Close()

	if err := fetch(); err != nil {
		t.Fatalf("fetch after a probe closed: %v", err)
	}
	if queries.Load() == before {
		t.Fatal("the node lookup after the probe closed never reached xray's resolver")
	}
}
