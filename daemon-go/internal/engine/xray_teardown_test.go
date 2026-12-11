package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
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
