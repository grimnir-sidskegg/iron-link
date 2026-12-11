package engine

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/sagernet/sing-box/adapter"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

// tagOutbound is an adapter.Outbound that only carries a tag — enough for the
// tracker's route-outcome classification.
type tagOutbound struct{ tag string }

func (o tagOutbound) Type() string           { return "stub" }
func (o tagOutbound) Tag() string            { return o.tag }
func (o tagOutbound) Network() []string      { return []string{N.NetworkTCP, N.NetworkUDP} }
func (o tagOutbound) Dependencies() []string { return nil }
func (o tagOutbound) DialContext(context.Context, string, M.Socksaddr) (net.Conn, error) {
	return nil, net.ErrClosed
}
func (o tagOutbound) ListenPacket(context.Context, M.Socksaddr) (net.PacketConn, error) {
	return nil, net.ErrClosed
}

// fakeClock is a settable unix-ms clock for destTable.now.
type fakeClock struct{ ms atomic.Int64 }

func (c *fakeClock) now() int64    { return c.ms.Load() }
func (c *fakeClock) set(ms int64)  { c.ms.Store(ms) }
func newClock(ms int64) *fakeClock { c := &fakeClock{}; c.set(ms); return c }
func ptrStr(s string) *string      { return &s }
func appMeta(path string) *adapter.ConnectionOwner {
	return &adapter.ConnectionOwner{ProcessPath: path}
}

func metaTo(app, domain, addr string) adapter.InboundContext {
	m := adapter.InboundContext{Destination: M.ParseSocksaddr(addr), Domain: domain}
	if app != "" {
		m.ProcessInfo = appMeta(app)
	}
	return m
}

func byHost(ds []DestinationBytes) map[string]DestinationBytes {
	out := make(map[string]DestinationBytes, len(ds))
	for _, d := range ds {
		out[d.App+"|"+d.Host] = d
	}
	return out
}

// TestDestinationKey: the sniffed domain wins (lower-cased, trailing dot
// dropped) and keeps the IP alongside; a requested domain (SOCKS by name) is
// used when nothing was sniffed; otherwise the IP is the key. The port is
// never part of the key.
func TestDestinationKey(t *testing.T) {
	cases := []struct {
		m          adapter.InboundContext
		host, ip   string
		domain     bool
		wantNoHost bool
	}{
		{m: metaTo("", "WWW.Example.COM.", "203.0.113.10:443"), host: "www.example.com", ip: "203.0.113.10", domain: true},
		{m: metaTo("", "", "example.org:80"), host: "example.org", domain: true},
		{m: metaTo("", "", "198.51.100.7:8443"), host: "198.51.100.7"},
		{m: metaTo("", "", "[::ffff:198.51.100.8]:443"), host: "198.51.100.8"},
		{m: metaTo("", "198.51.100.9", "198.51.100.9:443"), host: "198.51.100.9"},
		{m: metaTo("", "", "0.0.0.0:0"), wantNoHost: true},
	}
	for _, c := range cases {
		host, domain, addr, _ := destinationOf(c.m)
		ip := ""
		if addr.IsValid() {
			ip = addr.String()
		}
		if c.wantNoHost {
			if host != "" {
				t.Errorf("%v: host %q, want none", c.m.Destination, host)
			}
			continue
		}
		if host != c.host || ip != c.ip {
			t.Errorf("%v / %q: got host=%q ip=%q, want host=%q ip=%q", c.m.Destination, c.m.Domain, host, ip, c.host, c.ip)
		}
		if domain != c.domain {
			t.Errorf("%v: domain=%v, want %v", c.m.Destination, domain, c.domain)
		}
	}
}

// TestDestinationAggregation: connections to one host from one app fold into
// one entry (ports collected, bytes summed per outcome, last outcome kept,
// failed = closed without a byte back); different apps stay separate.
func TestDestinationAggregation(t *testing.T) {
	clk := newClock(1_000)
	tb := &destTable{now: clk.now}
	ff := "/usr/bin/firefox"

	a := tb.open(ff, metaTo(ff, "www.example.com", "203.0.113.10:443"), outcomeProxy)
	a.addUp(100)
	a.addDown(1000)
	clk.set(2_000)
	b := tb.open(ff, metaTo(ff, "www.example.com", "203.0.113.11:8443"), outcomeDirect)
	b.addUp(5)
	clk.set(3_000)
	b.close() // no byte back → failed
	b.close() // idempotent

	other := tb.open("", metaTo("", "www.example.com", "203.0.113.10:443"), outcomeProxy)
	other.addDown(7)

	got := byHost(tb.snapshot(nil, 0))
	if len(got) != 2 {
		t.Fatalf("entries = %d, want 2 (one per app): %+v", len(got), got)
	}
	d := got[ff+"|www.example.com"]
	if d.Up != 105 || d.Down != 1000 {
		t.Errorf("bytes = %d/%d, want 105/1000", d.Up, d.Down)
	}
	if d.ByRoute[outcomeProxy] != (RouteBytes{Up: 100, Down: 1000}) || d.ByRoute[outcomeDirect] != (RouteBytes{Up: 5}) {
		t.Errorf("by route = %+v", d.ByRoute)
	}
	if d.Route != outcomeDirect {
		t.Errorf("route = %q, want the latest connection's %q", d.Route, outcomeDirect)
	}
	if d.Connections != 2 || d.Active != 1 || d.Failed != 1 {
		t.Errorf("connections/active/failed = %d/%d/%d, want 2/1/1", d.Connections, d.Active, d.Failed)
	}
	if len(d.Ports) != 2 || d.Ports[0] != 443 || d.Ports[1] != 8443 {
		t.Errorf("ports = %v, want [443 8443]", d.Ports)
	}
	if !d.Domain || d.IP != "203.0.113.11" {
		t.Errorf("domain=%v ip=%q, want true / the latest IP", d.Domain, d.IP)
	}
	if d.FirstSeen != 1_000 || d.LastSeen != 2_000 {
		t.Errorf("first/last = %d/%d, want 1000/2000 (last byte at 2000, close moves nothing)", d.FirstSeen, d.LastSeen)
	}

	// A byte on the live connection moves last_seen without a close.
	clk.set(9_000)
	a.addDown(1)
	if d := byHost(tb.snapshot(&ff, 0))[ff+"|www.example.com"]; d.LastSeen != 9_000 || d.Down != 1001 {
		t.Errorf("after live byte: last=%d down=%d, want 9000/1001", d.LastSeen, d.Down)
	}
	a.close()
	if d := byHost(tb.snapshot(&ff, 0))[ff+"|www.example.com"]; d.Active != 0 || d.Failed != 1 || d.Down != 1001 {
		t.Errorf("after close: %+v", d)
	}
}

// TestDestinationSinceAndAppFilter: since drops entries last seen before it;
// the app filter selects one bucket ("" = unattributed) and nil = all.
func TestDestinationSinceAndAppFilter(t *testing.T) {
	clk := newClock(1_000)
	tb := &destTable{now: clk.now}
	tb.open("/a", metaTo("/a", "", "198.51.100.1:443"), outcomeProxy).close()
	clk.set(5_000)
	tb.open("/a", metaTo("/a", "", "198.51.100.2:443"), outcomeProxy).close()
	tb.open("", metaTo("", "", "198.51.100.3:443"), outcomeDirect).close()

	if n := len(tb.snapshot(nil, 0)); n != 3 {
		t.Errorf("all = %d, want 3", n)
	}
	recent := tb.snapshot(nil, 5_000)
	if len(recent) != 2 {
		t.Errorf("since 5000 = %d, want 2", len(recent))
	}
	if n := len(tb.snapshot(ptrStr("/a"), 0)); n != 2 {
		t.Errorf("app /a = %d, want 2", n)
	}
	un := tb.snapshot(ptrStr(""), 0)
	if len(un) != 1 || un[0].Host != "198.51.100.3" {
		t.Errorf("unattributed = %+v", un)
	}
	if n := len(tb.snapshot(ptrStr("/missing"), 0)); n != 0 {
		t.Errorf("unknown app = %d, want 0", n)
	}
	// Most recently seen first.
	all := tb.snapshot(nil, 0)
	if all[len(all)-1].Host != "198.51.100.1" {
		t.Errorf("order: last = %q, want the oldest", all[len(all)-1].Host)
	}
}

// TestDestinationEvictionPerApp: an app keeps at most maxDestsPerApp entries,
// dropping the least recently seen idle one; an entry with an open connection
// outlives older idle ones.
func TestDestinationEvictionPerApp(t *testing.T) {
	clk := newClock(1)
	tb := &destTable{now: clk.now}
	const app = "/usr/bin/torrent"
	// The very first destination stays open the whole time.
	pinned := tb.open(app, metaTo(app, "", "203.0.113.1:6881"), outcomeDirect)
	for i := 0; i < maxDestsPerApp+50; i++ {
		clk.set(int64(10 + i))
		tb.open(app, metaTo(app, "", fmt.Sprintf("198.51.%d.%d:6881", 100+i/250, i%250+1)), outcomeDirect).close()
	}
	got := tb.snapshot(nil, 0)
	if len(got) != maxDestsPerApp {
		t.Fatalf("entries = %d, want %d", len(got), maxDestsPerApp)
	}
	hosts := byHost(got)
	if _, ok := hosts[app+"|203.0.113.1"]; !ok {
		t.Error("the entry with an open connection was evicted")
	}
	if _, ok := hosts[app+"|198.51.100.1"]; ok {
		t.Error("the oldest idle entry survived")
	}
	// The newest is present.
	last := maxDestsPerApp + 49
	if _, ok := hosts[fmt.Sprintf("%s|198.51.%d.%d", app, 100+last/250, last%250+1)]; !ok {
		t.Error("the newest entry is missing")
	}
	pinned.close()
}

// TestDestinationEvictionGlobal: across many apps the table never exceeds
// maxDestsTotal.
func TestDestinationEvictionGlobal(t *testing.T) {
	clk := newClock(1)
	tb := &destTable{now: clk.now}
	for i := 0; i < maxDestsTotal+500; i++ {
		clk.set(int64(i + 1))
		app := fmt.Sprintf("/app/%d", i%40)
		tb.open(app, metaTo(app, fmt.Sprintf("h%d.example.com", i), "203.0.113.5:443"), outcomeProxy).close()
	}
	if n := len(tb.snapshot(nil, 0)); n != maxDestsTotal {
		t.Errorf("entries = %d, want %d", n, maxDestsTotal)
	}
	if tb.total != maxDestsTotal {
		t.Errorf("total = %d, want %d", tb.total, maxDestsTotal)
	}
	// The oldest are gone, the newest kept.
	if len(tb.snapshot(nil, int64(maxDestsTotal+500))) != 1 {
		t.Error("newest entry missing")
	}
	if len(tb.snapshot(nil, 0)) > 0 && tb.snapshot(nil, 0)[maxDestsTotal-1].LastSeen <= 500 {
		t.Error("an entry from the evicted range survived")
	}
}

// TestDestinationConcurrency hammers open / count / close / snapshot from many
// goroutines (run with -race); the totals must add up exactly.
func TestDestinationConcurrency(t *testing.T) {
	var c TrafficCounter
	const workers, conns, bytesPer = 16, 200, 10
	var wg sync.WaitGroup
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
				c.Destinations(nil, 0)
				c.AppTotals()
			}
		}
	}()
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			app := fmt.Sprintf("/app/%d", w%4)
			for i := 0; i < conns; i++ {
				m := metaTo(app, fmt.Sprintf("h%d.example.com", i%32), "203.0.113.20:443")
				s := c.dests.open(appKey(m), m, outcomeProxy)
				for k := 0; k < bytesPer; k++ {
					s.addUp(1)
					s.addDown(2)
				}
				s.close()
			}
		}(w)
	}
	wg.Wait()
	close(stop)
	var up, down, n, failed int64
	for _, d := range c.Destinations(nil, 0) {
		up += d.Up
		down += d.Down
		n += d.Connections
		failed += d.Failed
		if d.Active != 0 {
			t.Errorf("%s active = %d after all closed", d.Host, d.Active)
		}
	}
	if want := int64(workers * conns); n != want || up != want*bytesPer || down != want*bytesPer*2 || failed != 0 {
		t.Errorf("conns/up/down/failed = %d/%d/%d/%d, want %d/%d/%d/0", n, up, down, failed, want, want*bytesPer, want*bytesPer*2)
	}
}

// TestRoutedConnectionTracksDestination drives the real tracker entry point:
// bytes through the returned conn land in the destination entry, the entry is
// active until Close, and a connection closed before any byte came back (the
// router closing it after a failed dial) counts as failed.
func TestRoutedConnectionTracksDestination(t *testing.T) {
	var c TrafficCounter
	ff := "/usr/bin/firefox"

	inner, peer := net.Pipe()
	defer peer.Close()
	conn := c.RoutedConnection(context.Background(), inner, metaTo(ff, "www.example.com", "203.0.113.10:443"), nil, tagOutbound{tag: "direct"})

	go func() {
		peer.Write([]byte("hello")) // the app sends 5 bytes → upload
		io.ReadFull(peer, make([]byte, 3))
	}()
	if _, err := io.ReadFull(conn, make([]byte, 5)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte("abc")); err != nil { // reply to the app → download
		t.Fatal(err)
	}
	d := c.Destinations(&ff, 0)
	if len(d) != 1 || d[0].Host != "www.example.com" || d[0].Up != 5 || d[0].Down != 3 || d[0].Active != 1 || d[0].Route != outcomeDirect {
		t.Fatalf("live = %+v", d)
	}
	conn.Close()
	conn.Close()
	d = c.Destinations(&ff, 0)
	if d[0].Active != 0 || d[0].Failed != 0 || d[0].Connections != 1 {
		t.Errorf("after close = %+v", d[0])
	}

	// A connection the router closes with nothing received (dial failure).
	in2, peer2 := net.Pipe()
	defer peer2.Close()
	failedConn := c.RoutedConnection(context.Background(), in2, metaTo(ff, "", "198.51.100.7:443"), nil, tagOutbound{tag: "block"})
	failedConn.Close()
	got := byHost(c.Destinations(&ff, 0))[ff+"|198.51.100.7"]
	if got.Failed != 1 || got.Route != outcomeBlocked || got.Domain {
		t.Errorf("failed connection = %+v", got)
	}
	// The per-app and session totals still see the same bytes.
	if up, down := c.Totals(); up != 5 || down != 3 {
		t.Errorf("session totals = %d/%d, want 5/3", up, down)
	}
}

// TestRoutedFlowTracksDestination: a pre-matched TUN flow keys by its
// destination IP and folds on CloseFlow.
func TestRoutedFlowTracksDestination(t *testing.T) {
	var c TrafficCounter
	m := adapter.InboundContext{Destination: M.SocksaddrFrom(netip.MustParseAddr("203.0.113.30"), 53)}
	f := c.RoutedFlow(context.Background(), m, nil, tagOutbound{tag: "direct"})
	f.CountForward(40)
	f.CountReverse(80)
	f.CloseFlow(0)
	d := c.Destinations(ptrStr(""), 0)
	if len(d) != 1 || d[0].Host != "203.0.113.30" || d[0].Up != 40 || d[0].Down != 80 || d[0].Active != 0 || d[0].Failed != 0 {
		t.Errorf("flow = %+v", d)
	}
}

// TestDestinationTableMemoryBound pins the footprint of a FULL table (every
// cap reached, through eviction churn): about 250 bytes per entry, so the
// global cap keeps the whole history well under 1 MiB.
func TestDestinationTableMemoryBound(t *testing.T) {
	heap := func() uint64 {
		runtime.GC()
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	before := heap()
	tb := &destTable{}
	for a := 0; a < maxDestsTotal/maxDestsPerApp+2; a++ {
		app := fmt.Sprintf("/usr/lib/application-%02d/bin/application", a)
		for i := 0; i < maxDestsPerApp*2; i++ {
			m := metaTo(app, fmt.Sprintf("d%d.cdn-edge.example.com", i), "203.0.113.10:443")
			tb.open(app, m, outcomeProxy).close()
		}
	}
	grown := int64(heap()) - int64(before)
	if tb.total != maxDestsTotal {
		t.Fatalf("entries = %d, want the global cap %d", tb.total, maxDestsTotal)
	}
	t.Logf("full table: %d entries, %d bytes (%.0f B/entry)", tb.total, grown, float64(grown)/float64(tb.total))
	if grown > 1<<20 {
		t.Errorf("full destination table holds %d bytes, want under 1 MiB", grown)
	}
	runtime.KeepAlive(tb)
}

// TestDestinationRecycleIsolatesStaleHandles: an idle evicted entry is reused
// for the next new destination, starts from zero, and a late write through a
// handle from its previous life (a connection that already closed) does not
// land on the new host.
func TestDestinationRecycleIsolatesStaleHandles(t *testing.T) {
	clk := newClock(1)
	tb := &destTable{now: clk.now}
	const app = "/usr/bin/torrent"
	old := tb.open(app, metaTo(app, "", "203.0.113.1:6881"), outcomeDirect)
	old.addDown(10)
	old.close()
	oldEntry := old.entry
	for i := 1; i < maxDestsPerApp; i++ {
		clk.set(int64(1 + i))
		tb.open(app, metaTo(app, "", fmt.Sprintf("198.51.100.%d:6881", i)), outcomeDirect).close()
	}
	clk.set(10_000)
	fresh := tb.open(app, metaTo(app, "fresh.example.com", "203.0.113.2:443"), outcomeProxy)
	if fresh.entry != oldEntry {
		t.Fatal("the idle LRU entry was not recycled")
	}
	old.addUp(999) // late write from the closed connection
	old.addDown(999)
	got := byHost(tb.snapshot(nil, 0))
	if _, ok := got[app+"|203.0.113.1"]; ok {
		t.Error("evicted host still listed")
	}
	d := got[app+"|fresh.example.com"]
	if d.Up != 0 || d.Down != 0 || d.Connections != 1 || d.Failed != 0 || d.Active != 1 || d.Route != outcomeProxy || d.FirstSeen != 10_000 {
		t.Errorf("recycled entry = %+v, want a clean single open connection", d)
	}
	if len(d.Ports) != 1 || d.Ports[0] != 443 || d.IP != "203.0.113.2" {
		t.Errorf("recycled entry ports/ip = %v %q", d.Ports, d.IP)
	}
	fresh.close()
}
