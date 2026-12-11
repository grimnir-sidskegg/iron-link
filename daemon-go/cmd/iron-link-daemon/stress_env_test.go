package main

// The hermetic environment the stress, soak and throughput tests run
// against: an in-process xray server playing two working nodes (VLESS/tcp and
// Shadowsocks), an HTTP target, misbehaving node endpoints, and a manager
// whose profile points at all of them. Everything listens on 127.0.0.1 inside
// the test process; nothing leaves the host.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"ironlink/daemon/internal/api"
	"ironlink/daemon/internal/engine"
	"ironlink/daemon/internal/ipc"
	"ironlink/daemon/internal/store"
)

const (
	stressUUID     = "5d0c1f3a-7b2e-4c41-9a8f-2e6b1d9c4f70"
	stressSSMethod = "aes-128-gcm"
	stressSSPass   = "stress-test-password"

	// Working members: one dispatched through the xray bridge (core pinned
	// to xray), two served by sing-box natively.
	nodeXray     = "xr-vless"
	nodeNative   = "sb-vless"
	nodeNativeSS = "sb-ss"
	// Misbehaving members.
	nodeHole     = "bad-hole"      // native; accepts TCP, never answers
	nodeHoleXray = "bad-hole-xray" // the same endpoint through the xray bridge
	nodeReset    = "bad-reset"     // native; resets every connection after the first read
	nodeSlow     = "bad-slow"      // native; a working node behind a throttled relay
)

var goodMembers = []string{nodeXray, nodeNative, nodeNativeSS}

// soakMode reports whether the long mode is requested (IRON_LINK_SOAK=1).
func soakMode() bool { return os.Getenv("IRON_LINK_SOAK") != "" }

// soakInt returns def, or the env override when set to a positive integer.
func soakInt(env string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(env)); err == nil && v > 0 {
		return v
	}
	return def
}

type stressEnv struct {
	tb        testing.TB
	m         *manager
	webAddr   string // host:port of the HTTP target
	bigBody   []byte
	holeConns sync.WaitGroup
}

// newStressEnv starts every mock endpoint, builds a store whose profile
// carries one node per endpoint, and returns a manager over it (idle). All of
// it is torn down by tb.Cleanup.
func newStressEnv(tb testing.TB, bigSize int) *stressEnv {
	tb.Helper()
	e := &stressEnv{tb: tb, bigBody: makeBody(bigSize)}
	e.webAddr = e.startWeb()

	vlessPort, ssPort := stressFreePort(tb), stressFreePort(tb)
	server, err := engine.BuildXray([]byte(fmt.Sprintf(`{
		"log": {"loglevel": "none"},
		"inbounds": [
			{"listen": "127.0.0.1", "port": %d, "protocol": "vless",
			 "settings": {"clients": [{"id": %q}], "decryption": "none"},
			 "streamSettings": {"network": "tcp"}},
			{"listen": "127.0.0.1", "port": %d, "protocol": "shadowsocks",
			 "settings": {"method": %q, "password": %q, "network": "tcp,udp"}}
		],
		"outbounds": [{"protocol": "freedom", "settings": {"finalRules": [{"action": "allow"}]}}]
	}`, vlessPort, stressUUID, ssPort, stressSSMethod, stressSSPass)))
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { server.Close() })

	vlessAddr := fmt.Sprintf("127.0.0.1:%d", vlessPort)
	holeAddr := e.startHole()
	resetAddr := startResetter(tb)
	slowAddr := startThrottledRelay(tb, vlessAddr, 2048, 10*time.Millisecond)

	vless := func(addr, name string) string {
		return fmt.Sprintf("vless://%s@%s?type=tcp&security=none&encryption=none#%s", stressUUID, addr, name)
	}
	ssUser := base64.RawURLEncoding.EncodeToString([]byte(stressSSMethod + ":" + stressSSPass))
	links := []string{
		vless(vlessAddr, nodeXray),
		vless(vlessAddr, nodeNative),
		fmt.Sprintf("ss://%s@127.0.0.1:%d#%s", ssUser, ssPort, nodeNativeSS),
		vless(holeAddr, nodeHole),
		vless(holeAddr, nodeHoleXray),
		vless(resetAddr, nodeReset),
		vless(slowAddr, nodeSlow),
	}

	m := newManager(store.OpenAt(tb.TempDir()))
	m.hub = ipc.NewHub(m.Snapshot)
	m.socksPort = stressFreePort(tb)
	e.m = m
	e.mustOK(api.Request{Command: api.CmdCreateProfile, Profile: strPtr("main")}, api.StatusOk)
	e.mustOK(api.Request{Command: api.CmdSetActiveProfile, Profile: strPtr("main")}, api.StatusOk)
	for _, l := range links {
		e.mustOK(api.Request{Command: api.CmdAddNode, URL: &l}, api.StatusOk)
	}
	xray := api.CoreXray
	for _, n := range []string{nodeXray, nodeHoleXray} {
		e.mustOK(api.Request{Command: api.CmdSetNodePrefs, Node: strPtr(n), CoreOverride: &xray}, api.StatusOk)
	}
	// The session is stopped before the endpoints go (cleanups run LIFO).
	tb.Cleanup(func() { m.Handle(api.Request{Command: api.CmdStop}) })
	return e
}

func (e *stressEnv) mustOK(req api.Request, want string) api.Response {
	e.tb.Helper()
	resp := e.m.Handle(req)
	if resp.Status != want {
		e.tb.Fatalf("%s: got %+v, want status %s", req.Command, resp, want)
	}
	return resp
}

func (e *stressEnv) activate(node string) {
	e.tb.Helper()
	e.mustOK(api.Request{Command: api.CmdActivate, Node: strPtr(node)}, api.StatusActivated)
}

func (e *stressEnv) switchTo(node string) {
	e.tb.Helper()
	e.mustOK(api.Request{Command: api.CmdSwitchNode, Node: strPtr(node)}, api.StatusSwitched)
}

func (e *stressEnv) stop() {
	e.tb.Helper()
	e.mustOK(api.Request{Command: api.CmdStop}, api.StatusStopped)
}

func (e *stressEnv) socksAddr() string { return fmt.Sprintf("127.0.0.1:%d", e.m.socksPort) }

func (e *stressEnv) url(path string) string { return "http://" + e.webAddr + path }

// client returns an HTTP client that reaches the target through the
// session's SOCKS inbound. It bounds only the wait for response headers, so
// held requests can outlive it; callers bound whole requests by context.
// Keep-alives are off unless asked for, so every request is a fresh
// connection across both cores.
func (e *stressEnv) client(headerTimeout time.Duration, keepAlive bool) (*http.Client, *http.Transport) {
	tr := &http.Transport{
		Proxy:                 http.ProxyURL(&url.URL{Scheme: "socks5", Host: e.socksAddr()}),
		DisableKeepAlives:     !keepAlive,
		DisableCompression:    true,
		ResponseHeaderTimeout: headerTimeout,
	}
	return &http.Client{Transport: tr}, tr
}

// startWeb serves the HTTP target:
//
//	/small  a short body
//	/big    the env's large body
//	/hold   headers, then nothing until the client goes away
//	/reset  headers and part of the body, then a TCP reset
func (e *stressEnv) startWeb() string {
	mux := http.NewServeMux()
	mux.HandleFunc("/small", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
	})
	mux.HandleFunc("/big", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(e.bigBody)))
		w.Write(e.bigBody)
	})
	mux.HandleFunc("/hold", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	mux.HandleFunc("/reset", func(w http.ResponseWriter, r *http.Request) {
		c, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		fmt.Fprintf(buf, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n", len(e.bigBody))
		buf.Write(e.bigBody[:len(e.bigBody)/8])
		buf.Flush()
		resetConn(c)
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		e.tb.Fatal(err)
	}
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	e.tb.Cleanup(func() { srv.Close() })
	return ln.Addr().String()
}

// startHole accepts connections and never writes to them; each one is held
// until its peer closes it, so a connection the daemon fails to close shows
// up as a goroutine and a descriptor here.
func (e *stressEnv) startHole() string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		e.tb.Fatal(err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
			go func() {
				io.Copy(io.Discard, c)
				c.Close()
			}()
		}
	}()
	e.tb.Cleanup(func() {
		ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			c.Close()
		}
	})
	return ln.Addr().String()
}

// startResetter accepts, reads the first bytes of each connection, then
// resets it.
func startResetter(tb testing.TB) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				c.SetReadDeadline(time.Now().Add(5 * time.Second))
				c.Read(make([]byte, 512))
				resetConn(c)
			}()
		}
	}()
	tb.Cleanup(func() { ln.Close() })
	return ln.Addr().String()
}

// startThrottledRelay forwards every connection to target, moving at most
// chunk bytes per delay in each direction.
func startThrottledRelay(tb testing.TB, target string, chunk int, delay time.Duration) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	pipe := func(dst, src net.Conn) {
		buf := make([]byte, chunk)
		for {
			n, err := src.Read(buf)
			if n > 0 {
				time.Sleep(delay)
				if _, werr := dst.Write(buf[:n]); werr != nil {
					break
				}
			}
			if err != nil {
				break
			}
		}
		dst.Close()
		src.Close()
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				up, err := net.DialTimeout("tcp", target, 5*time.Second)
				if err != nil {
					c.Close()
					return
				}
				go pipe(up, c)
				pipe(c, up)
			}()
		}
	}()
	tb.Cleanup(func() { ln.Close() })
	return ln.Addr().String()
}

func resetConn(c net.Conn) {
	if tc, ok := c.(*net.TCPConn); ok {
		tc.SetLinger(0)
	}
	c.Close()
}

func makeBody(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*7 + i>>9)
	}
	return b
}

func stressFreePort(tb testing.TB) int {
	tb.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// fetch GETs path through c and reads the whole body; it fails unless the
// status is 200 and the body has the expected length (want < 0 skips the
// length check).
func fetch(ctx context.Context, c *http.Client, u string, want int) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	n, err := io.Copy(io.Discard, resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	if want >= 0 && int(n) != want {
		return fmt.Errorf("body %d bytes, want %d", n, want)
	}
	return nil
}

// openHold starts a /hold request and returns once its headers arrived
// (failing after openWait); the request then lives until cancel is called or
// the path through the cores is cut. done is closed when the body read ends.
func openHold(c *http.Client, u string, openWait time.Duration) (cancel context.CancelFunc, done <-chan struct{}, err error) {
	ctx, cancel := context.WithCancel(context.Background())
	timer := time.AfterFunc(openWait, cancel)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	resp, err := c.Do(req)
	if !timer.Stop() && err == nil {
		resp.Body.Close()
		err = context.DeadlineExceeded
	}
	if err != nil {
		cancel()
		return nil, nil, err
	}
	ch := make(chan struct{})
	go func() {
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		close(ch)
	}()
	return cancel, ch, nil
}

// --- resource accounting ---

type resources struct {
	goroutines int
	fds        int // -1 when not measurable on this OS
	heap       uint64
}

func (r resources) String() string {
	return fmt.Sprintf("goroutines=%d fds=%d heap=%.1fMiB", r.goroutines, r.fds, float64(r.heap)/(1<<20))
}

func openFDs() int {
	if runtime.GOOS != "linux" {
		return -1
	}
	ents, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return -1
	}
	return len(ents)
}

func measure() resources {
	runtime.GC()
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return resources{goroutines: runtime.NumGoroutine(), fds: openFDs(), heap: ms.HeapAlloc}
}

// leakBudget is how far above the baseline the counts may settle.
type leakBudget struct {
	goroutines int
	fds        int
	heap       uint64
}

var defaultLeakBudget = leakBudget{goroutines: 5, fds: 5, heap: 48 << 20}

// awaitBaseline polls (GC included) until goroutines and descriptors are
// back within budget of base, for up to wait. On timeout it fails the test
// with the remaining excess and the top goroutine stacks. The heap is
// checked once the counts have settled.
func awaitBaseline(tb testing.TB, base resources, budget leakBudget, wait time.Duration) resources {
	tb.Helper()
	deadline := time.Now().Add(wait)
	var cur resources
	for {
		cur = measure()
		gOK := cur.goroutines <= base.goroutines+budget.goroutines
		fOK := base.fds < 0 || cur.fds <= base.fds+budget.fds
		if gOK && fOK {
			break
		}
		if time.Now().After(deadline) {
			tb.Fatalf("resources did not return to baseline within %v:\n  baseline %v\n  current  %v\n  budget   +%d goroutines, +%d fds\n%s",
				wait, base, cur, budget.goroutines, budget.fds, goroutineDump(25))
		}
		time.Sleep(100 * time.Millisecond)
	}
	if cur.heap > base.heap+budget.heap {
		tb.Fatalf("heap did not return to baseline: baseline %v, current %v (budget +%d MiB)", base, cur, budget.heap>>20)
	}
	return cur
}

// goroutineDump returns the goroutine profile grouped by identical stacks
// (largest groups first), trimmed to the top groups.
func goroutineDump(groups int) string {
	var buf bytes.Buffer
	pprof.Lookup("goroutine").WriteTo(&buf, 1)
	var out strings.Builder
	sc := bufio.NewScanner(&buf)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	seen := 0
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			seen++
			if seen >= groups {
				out.WriteString("... (trimmed)\n")
				break
			}
		}
		out.WriteString(line)
		out.WriteByte('\n')
	}
	return out.String()
}

// awaitPortFree asserts the SOCKS port can be bound again after a stop.
func awaitPortFree(tb testing.TB, addr string, wait time.Duration) {
	tb.Helper()
	deadline := time.Now().Add(wait)
	for {
		ln, err := net.Listen("tcp", addr)
		if err == nil {
			ln.Close()
			return
		}
		if time.Now().After(deadline) {
			tb.Fatalf("SOCKS port %s still bound %v after stop: %v", addr, wait, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// awaitAll waits for every channel to close, failing after wait with how
// many are still open.
func awaitAll(tb testing.TB, what string, chans []<-chan struct{}, wait time.Duration) {
	tb.Helper()
	deadline := time.After(wait)
	for i, ch := range chans {
		select {
		case <-ch:
		case <-deadline:
			open := 0
			for _, c := range chans[i:] {
				select {
				case <-c:
				default:
					open++
				}
			}
			tb.Fatalf("%d of %d %s still open %v later\n%s", open, len(chans), what, wait, goroutineDump(15))
		}
	}
}
