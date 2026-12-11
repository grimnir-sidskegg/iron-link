// Per-app destination history: which hosts (sniffed domain, else destination
// IP) each app talked to during the CURRENT session, with bytes, connection
// counts and first/last-seen times.
//
// The history is session-scoped and memory-only by design: it lives inside the
// session's TrafficCounter (a new session starts empty), it is never persisted,
// never logged, and never copied into a doctor / diagnose / network report or a
// log download. The only way out is the traffic_destinations verb.
//
// Hot path: a connection counts its bytes straight into its destination
// entry's per-outcome atomics (no lock); the table's mutex is taken only when
// a connection opens (entry lookup / insert / eviction) and when a snapshot
// is read. Closing a connection is lock-free too.
//
// Memory: an entry is one fixed-size 160-byte struct (no per-entry maps or
// slices) plus its host string and its slot in the app's host map — about
// 250 bytes. The caps below bound the whole table at maxDestsTotal entries
// (~0.5 MiB), and evicted entries are recycled in place (see destEntry).

package engine

import (
	"net/netip"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sagernet/sing-box/adapter"
)

// Destination history bounds. A torrent client or a browser can reach
// thousands of hosts in a session; each app keeps its most recently seen
// destinations and the whole table is capped, evicting the least recently
// seen entry (entries with open connections are evicted last).
const (
	maxDestsPerApp  = 256
	maxDestsTotal   = 2048
	maxPortsPerDest = 4
)

// outcomeIndex maps the routeOutcome constants onto an entry's fixed counter
// slots; outcomeNames is the reverse.
var outcomeNames = [...]string{outcomeDirect, outcomeProxy, outcomeBlocked, outcomeDPI}

func outcomeIndex(outcome string) uint8 {
	for i, n := range outcomeNames {
		if n == outcome {
			return uint8(i)
		}
	}
	return 1 // proxy: the selector and any node tag
}

// DestinationBytes is a snapshot of one (app, destination) pair.
type DestinationBytes struct {
	// App is the owning executable path ("" = the unattributed bucket).
	App string
	// Host is the destination key: the sniffed / requested domain when known,
	// else the destination IP literal. The port is not part of the key.
	Host string
	// Domain reports whether Host is a domain name (false = an IP literal).
	Domain bool
	// IP is the last destination IP seen for a domain entry ("" when the
	// connection carried only the domain, e.g. a SOCKS domain request).
	IP string
	// Ports are the distinct destination ports seen (at most maxPortsPerDest),
	// in first-seen order.
	Ports []uint16
	Up    int64
	Down  int64
	// ByRoute splits Up/Down per route outcome (routeOutcome constants); one
	// key per outcome any connection took, zero bytes included.
	ByRoute map[string]RouteBytes
	// Route is the route outcome of the most recent connection.
	Route string
	// Connections counts every connection opened; Active those still open.
	Connections int64
	Active      int
	// Failed counts closed connections that never received a single byte
	// back (dial error, refused, reset or timeout before any reply, block).
	Failed int64
	// FirstSeen / LastSeen are unix milliseconds: the first connection's
	// open, and the latest of any open / byte transfer.
	FirstSeen int64
	LastSeen  int64
}

// appDests is one app's destinations; its path string is shared by all of
// them (one copy per app, not per entry).
type appDests struct {
	path  string
	hosts map[string]*destEntry
}

// destEntry is one (app, host) pair. The counters are atomics written by the
// connections themselves; the remaining fields change only under
// destTable.mu (at open / recycle).
//
// An evicted entry with no open connection is RECYCLED for the next new
// destination instead of being dropped: the live set then stays in the same
// few memory slots however many hosts a session churns through (allocating a
// fresh entry per new host scattered the survivors across the heap and kept
// ~1.6 MiB of mostly empty spans resident). gen tells a stale connection
// handle (a late write after its connection closed) from the entry's new
// life, so its bytes are dropped instead of landing on another host.
type destEntry struct {
	app       *appDests
	host      string
	ip        netip.Addr // last IP for a domain entry (no heap for v4/v6)
	bytes     [len(outcomeNames)]struct{ up, down atomic.Int64 }
	lastSeen  atomic.Int64
	firstSeen int64
	conns     atomic.Int32
	failed    atomic.Int32
	active    atomic.Int32
	gen       atomic.Uint32
	ports     [maxPortsPerDest]uint16
	domain    bool
	outcomes  uint8 // bit i set = outcomeNames[i] carried a connection
	lastRoute uint8
}

func (e *destEntry) touch(now int64) {
	if e.lastSeen.Load() < now {
		e.lastSeen.Store(now)
	}
}

// connStat is one live connection's handle on its entry.
type connStat struct {
	entry   *destEntry
	table   *destTable
	gen     uint32 // entry.gen at open; a mismatch = the entry was recycled
	outcome uint8
	replied atomic.Bool // received at least one byte back
	done    atomic.Bool
}

// live reports whether the handle still belongs to its entry's current life.
func (s *connStat) live() bool {
	return s != nil && s.entry.gen.Load() == s.gen
}

func (s *connStat) addUp(n int64) {
	if !s.live() {
		return
	}
	s.entry.bytes[s.outcome].up.Add(n)
	if !s.live() {
		// Recycled between the check and the add: take the bytes back off
		// the entry's new host.
		s.entry.bytes[s.outcome].up.Add(-n)
		return
	}
	s.entry.touch(s.table.nowMs())
}

func (s *connStat) addDown(n int64) {
	if !s.live() {
		return
	}
	s.entry.bytes[s.outcome].down.Add(n)
	if !s.live() {
		s.entry.bytes[s.outcome].down.Add(-n) // see addUp
		return
	}
	if !s.replied.Load() {
		s.replied.Store(true)
	}
	s.entry.touch(s.table.nowMs())
}

// close ends the connection exactly once (lock-free): it is no longer active,
// and counts as failed if nothing ever came back.
func (s *connStat) close() {
	if s == nil || !s.done.CompareAndSwap(false, true) {
		return
	}
	s.entry.active.Add(-1)
	if !s.replied.Load() {
		s.entry.failed.Add(1)
	}
}

// destTable is the bounded (app → host → entry) history.
type destTable struct {
	mu    sync.Mutex
	apps  map[string]*appDests
	total int
	// now is the clock (unix ms); nil = the wall clock. A test hook.
	now func() int64
}

func (t *destTable) nowMs() int64 {
	if t.now != nil {
		return t.now()
	}
	return time.Now().UnixMilli()
}

// destinationOf derives the destination key from a routed connection's
// metadata: the sniffed domain (TLS SNI / HTTP Host / QUIC), else a domain
// the inbound received (a SOCKS / HTTP proxy request by name), else the
// destination IP. ip is the destination IP when a domain is the key.
func destinationOf(m adapter.InboundContext) (host string, domain bool, ip netip.Addr, port uint16) {
	port = m.Destination.Port
	if m.Destination.IsIP() {
		ip = m.Destination.Addr.Unmap()
	} else if len(m.DestinationAddresses) > 0 {
		ip = m.DestinationAddresses[0].Unmap()
	}
	for _, name := range []string{m.Domain, m.Destination.Fqdn} {
		d := normalizeDomain(name)
		if d == "" {
			continue
		}
		if a, err := netip.ParseAddr(d); err == nil { // an IP literal (e.g. Host: 198.51.100.9)
			return a.Unmap().String(), false, netip.Addr{}, port
		}
		return d, true, ip, port
	}
	if m.Destination.IsIP() && !m.Destination.Addr.IsUnspecified() {
		return ip.String(), false, netip.Addr{}, port
	}
	return "", false, netip.Addr{}, port
}

// normalizeDomain lower-cases a domain and drops a trailing dot.
func normalizeDomain(d string) string {
	d = strings.TrimSpace(d)
	d = strings.TrimSuffix(d, ".")
	for i := 0; i < len(d); i++ {
		if c := d[i]; c >= 'A' && c <= 'Z' {
			return strings.ToLower(d)
		}
	}
	return d
}

// open registers a new connection for the (app, destination) of metadata and
// returns its handle; nil when the destination is unknown (nothing to key).
func (t *destTable) open(app string, m adapter.InboundContext, outcome string) *connStat {
	s := new(connStat)
	if !t.attach(s, app, m, outcome) {
		return nil
	}
	return s
}

// attach is open into a caller-owned connStat (embedded in the connection
// wrapper, so a tracked connection costs one allocation, not two). It
// reports false when the destination is unknown and s stays unused.
func (t *destTable) attach(s *connStat, app string, m adapter.InboundContext, outcome string) bool {
	host, domain, ip, port := destinationOf(m)
	if host == "" {
		return false
	}
	oi := outcomeIndex(outcome)
	now := t.nowMs()
	t.mu.Lock()
	e := t.entryLocked(app, host, now)
	if domain {
		e.domain = true
		if ip.IsValid() {
			e.ip = ip
		}
	}
	if port != 0 {
		for i := range e.ports {
			if e.ports[i] == port {
				break
			}
			if e.ports[i] == 0 {
				e.ports[i] = port
				break
			}
		}
	}
	e.outcomes |= 1 << oi
	e.lastRoute = oi
	e.conns.Add(1)
	e.active.Add(1)
	e.touch(now)
	t.mu.Unlock()
	s.entry, s.table, s.gen, s.outcome = e, t, e.gen.Load(), oi
	return true
}

// entryLocked finds or creates the (app, host) entry, evicting to stay inside
// the per-app and global caps. Caller holds t.mu.
func (t *destTable) entryLocked(app, host string, now int64) *destEntry {
	if t.apps == nil {
		t.apps = make(map[string]*appDests)
	}
	a := t.apps[app]
	if a == nil {
		a = &appDests{path: app, hosts: make(map[string]*destEntry)}
		t.apps[app] = a
	}
	if e := a.hosts[host]; e != nil {
		return e
	}
	var spare *destEntry
	if len(a.hosts) >= maxDestsPerApp {
		spare = t.evictLocked(a, oldestIn(a.hosts))
	}
	if t.total >= maxDestsTotal {
		var victim *destEntry
		for _, other := range t.apps {
			if c := oldestIn(other.hosts); c != nil && evictsBefore(c, victim) {
				victim = c
			}
		}
		if v := t.evictLocked(a, victim); spare == nil {
			spare = v
		}
	}
	e := spare
	if e == nil || e.active.Load() != 0 {
		e = new(destEntry) // an evicted entry with open connections stays theirs
	} else {
		e.reset()
	}
	// Clone: the sniffed name may be a slice of a larger request buffer that
	// the entry must not keep alive.
	e.app, e.host, e.firstSeen = a, strings.Clone(host), now
	e.lastSeen.Store(now)
	a.hosts[host] = e
	t.total++
	return e
}

// reset clears a recycled entry for its next destination and bumps its
// generation, cutting off every handle from its previous life. Caller holds
// t.mu; the entry has no open connection.
func (e *destEntry) reset() {
	e.gen.Add(1)
	for i := range e.bytes {
		e.bytes[i].up.Store(0)
		e.bytes[i].down.Store(0)
	}
	e.conns.Store(0)
	e.failed.Store(0)
	e.ip = netip.Addr{}
	e.ports = [maxPortsPerDest]uint16{}
	e.domain = false
	e.outcomes = 0
	e.lastRoute = 0
}

// evictsBefore orders eviction candidates: idle entries (no open connection)
// before active ones, then the least recently seen first. A nil b loses.
func evictsBefore(a, b *destEntry) bool {
	if b == nil {
		return true
	}
	aActive, bActive := a.active.Load() > 0, b.active.Load() > 0
	if aActive != bActive {
		return !aActive
	}
	if al, bl := a.lastSeen.Load(), b.lastSeen.Load(); al != bl {
		return al < bl
	}
	return a.host < b.host
}

func oldestIn(hosts map[string]*destEntry) *destEntry {
	var victim *destEntry
	for _, e := range hosts {
		if evictsBefore(e, victim) {
			victim = e
		}
	}
	return victim
}

// evictLocked removes e from the table and returns it (nil when it was not
// there) so the caller can recycle it. Its still-open connections, if any,
// keep a pointer to the detached entry and count into it harmlessly until
// they close. keep is the app being inserted into: its (possibly now empty) host
// map stays so the caller's reference remains valid.
func (t *destTable) evictLocked(keep *appDests, e *destEntry) *destEntry {
	if e == nil || e.app.hosts[e.host] != e {
		return nil
	}
	delete(e.app.hosts, e.host)
	t.total--
	if len(e.app.hosts) == 0 && e.app != keep {
		delete(t.apps, e.app.path)
	}
	return e
}

// snapshot returns the entries whose last-seen time is at or after since
// (0 = all), for one app when app is non-nil ("" = the unattributed bucket),
// most recently seen first.
func (t *destTable) snapshot(app *string, since int64) []DestinationBytes {
	t.mu.Lock()
	var out []DestinationBytes
	for path, a := range t.apps {
		if app != nil && *app != path {
			continue
		}
		for _, e := range a.hosts {
			if e.lastSeen.Load() >= since {
				out = append(out, e.snapshotLocked())
			}
		}
	}
	t.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].LastSeen != out[j].LastSeen {
			return out[i].LastSeen > out[j].LastSeen
		}
		if out[i].App != out[j].App {
			return out[i].App < out[j].App
		}
		return out[i].Host < out[j].Host
	})
	return out
}

// snapshotLocked reads one entry. Caller holds the table mutex (for the
// open-time fields; the counters are atomics).
func (e *destEntry) snapshotLocked() DestinationBytes {
	d := DestinationBytes{
		App: e.app.path, Host: e.host, Domain: e.domain,
		ByRoute:     make(map[string]RouteBytes, 2),
		Route:       outcomeNames[e.lastRoute],
		Connections: int64(e.conns.Load()),
		Active:      int(e.active.Load()),
		Failed:      int64(e.failed.Load()),
		FirstSeen:   e.firstSeen,
		LastSeen:    e.lastSeen.Load(),
	}
	if e.ip.IsValid() {
		d.IP = e.ip.String()
	}
	for _, p := range e.ports {
		if p == 0 {
			break
		}
		d.Ports = append(d.Ports, p)
	}
	for i := range e.bytes {
		if e.outcomes&(1<<i) == 0 {
			continue
		}
		rb := RouteBytes{Up: e.bytes[i].up.Load(), Down: e.bytes[i].down.Load()}
		d.ByRoute[outcomeNames[i]] = rb
		d.Up += rb.Up
		d.Down += rb.Down
	}
	return d
}
