// Bounding an xray instance's network work to its lifetime.
//
// xray's Instance.Close stops the instance's features but does not reach the
// sockets its transports already own. xhttp is the visible case: its HTTP
// requests run on context.WithoutCancel(ctx) (splithttp/client.go OpenStream,
// PostPacket) and its connection pool lives in a process-wide map
// (splithttp/dialer.go globalDialerMap), so after Close a connect to a dead
// node keeps going until xray's 16 s system-dialer timeout
// (transport/internet/system_dialer.go), a TLS/REALITY handshake stalled by a
// silent server never ends, and pooled connections stay open — each logging
// as if the session were still alive.
//
// Every socket xray opens goes through its system dialer, and the dial
// context of the proxy transports still carries the owning instance
// (core.FromContext — WithoutCancel keeps values). So the daemon installs a
// dialer that, for an instance built by BuildXray, ties the dial to the
// instance's lifetime: a pending dial is cancelled, every socket it produced
// is closed when the instance closes, and later dials are refused. The hook is
// an instance feature, so Instance.Close runs it whoever closes the instance
// (session or ephemeral probe). Conns are returned unwrapped: xray
// type-asserts them (*net.TCPConn, *internet.PacketConnWrapper).
//
// Passed through unchanged:
//   - dials whose context carries no BuildXray instance (validate.go builds
//     without starting; xray's gRPC transport dials on grpc-go's own context,
//     which drops the instance — its pooled connections are not bounded here);
//   - xray DNS queries (inbound tag xrayDNSTag). xray resolves a node domain
//     through a PROCESS-WIDE dns client, the one of the instance constructed
//     last (core.New → internet.InitSystemDialer) — after a latency probe that
//     is the probe, possibly closed by now, while the session or a parallel
//     probe still resolves through it. Refusing its queries would break their
//     node lookups.

package engine

import (
	"context"
	"errors"
	"net"
	"sync"
	"syscall"

	xnet "github.com/xtls/xray-core/common/net"
	xsession "github.com/xtls/xray-core/common/session"
	xcore "github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/transport/internet"
)

func init() {
	internet.UseAlternativeSystemDialer(lifetimeDialer{inner: &internet.DefaultSystemDialer{}})
}

// errXrayClosed is returned for a dial attempted after its instance closed.
var errXrayClosed = errors.New("xray instance closed")

// xrayDNSTag is the "dns.tag" of every compiled xray config (compile.go):
// xray stamps it as the inbound tag of its DNS queries' dispatch.
const xrayDNSTag = "dns-internal"

// lifetimeDialer is the process-wide xray system dialer (see the file comment).
type lifetimeDialer struct {
	inner internet.SystemDialer
}

func (d lifetimeDialer) Dial(ctx context.Context, src xnet.Address, dest xnet.Destination, sockopt *internet.SocketConfig) (net.Conn, error) {
	var t *xrayConnTracker
	// DNS first: a DNS query can run on an instance still being built (core.New
	// already made its dns client the process-wide one, before BuildXray adds
	// the tracker), when reading its feature list would race AddFeature. Every
	// other dial comes after Start, when the list no longer changes; a closed
	// instance keeps its tracker.
	if in := xsession.InboundFromContext(ctx); in != nil && in.Tag == xrayDNSTag {
		return d.inner.Dial(ctx, src, dest, sockopt)
	}
	if inst := xcore.FromContext(ctx); inst != nil {
		t, _ = inst.GetFeature((*xrayConnTracker)(nil)).(*xrayConnTracker)
	}
	if t == nil {
		return d.inner.Dial(ctx, src, dest, sockopt)
	}
	dctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(t.ctx, cancel)
	conn, err := d.inner.Dial(dctx, src, dest, sockopt)
	stop()
	cancel()
	if err != nil {
		if t.ctx.Err() != nil {
			return nil, errXrayClosed
		}
		return nil, err
	}
	if !t.add(conn) {
		conn.Close()
		return nil, errXrayClosed
	}
	return conn, nil
}

func (d lifetimeDialer) DestIpAddress() net.IP { return d.inner.DestIpAddress() }

// xrayConnTracker is the per-instance feature holding the sockets the
// instance dialed. Closing it (Instance.Close) cancels pending dials and
// closes every socket still open.
type xrayConnTracker struct {
	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	conns   map[net.Conn]struct{}
	pruneAt int
}

// minPruneAt is the set size below which closed sockets are not swept.
const minPruneAt = 64

// trackXrayConns attaches a tracker to inst. It must run before inst.Start:
// AddFeature only registers (and so later closes) a feature on an instance
// that is not running yet.
func trackXrayConns(inst *xcore.Instance) error {
	ctx, cancel := context.WithCancel(context.Background())
	t := &xrayConnTracker{ctx: ctx, cancel: cancel, conns: map[net.Conn]struct{}{}, pruneAt: minPruneAt}
	if err := inst.AddFeature(t); err != nil {
		cancel()
		return err
	}
	return nil
}

// Type implements features.Feature; the key is private to this package.
func (*xrayConnTracker) Type() interface{} { return (*xrayConnTracker)(nil) }

func (*xrayConnTracker) Start() error { return nil }

// Close cancels the instance's pending dials and closes its open sockets;
// later dials are refused. Instance.Close calls it; repeated calls are no-ops.
func (t *xrayConnTracker) Close() error {
	t.cancel()
	t.mu.Lock()
	conns := t.conns
	t.conns = nil
	t.mu.Unlock()
	for c := range conns {
		_ = c.Close()
	}
	return nil
}

// add records c; false once the tracker is closed. Sockets the transports
// closed themselves are swept when the set doubles, keeping it near the
// number of open sockets at amortized O(1) per dial.
func (t *xrayConnTracker) add(c net.Conn) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.conns == nil {
		return false
	}
	if len(t.conns) >= t.pruneAt {
		for k := range t.conns {
			if connClosed(k) {
				delete(t.conns, k)
			}
		}
		t.pruneAt = max(minPruneAt, 2*len(t.conns))
	}
	t.conns[c] = struct{}{}
	return true
}

// connClosed reports whether c's socket is already closed. A conn whose state
// cannot be read is treated as open and kept until the instance closes.
func connClosed(c net.Conn) bool {
	var sc syscall.Conn
	switch v := c.(type) {
	case *internet.PacketConnWrapper:
		sc, _ = v.PacketConn.(syscall.Conn)
	case syscall.Conn:
		sc = v
	}
	if sc == nil {
		return false
	}
	rc, err := sc.SyscallConn()
	if err != nil {
		return true
	}
	return rc.Control(func(uintptr) {}) != nil
}
