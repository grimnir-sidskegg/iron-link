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
// Every xray socket also passes xrayControl (dialmark_*.go), registered as an
// xray dialer controller, which applies the same TUN exemption sing-box gives
// its own sockets; and a node server given by domain is resolved here through
// the user's DNS settings (noderesolve.go) — the compiled configs give xray no
// resolver of its own.
//
// Dials whose context carries no BuildXray instance (validate.go builds without
// starting; xray's gRPC transport dials on grpc-go's own context, which drops
// the instance) get the exemption and the resolution but are not bounded to an
// instance's lifetime — gRPC's pooled connections are not closed at instance
// Close. They are kept in unownedConns, so a default-interface change still
// closes them.

package engine

import (
	"context"
	"errors"
	"net"
	"sync"
	"syscall"
	"time"

	xnet "github.com/xtls/xray-core/common/net"
	xcore "github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/transport/internet"
)

func init() {
	// Registered before the alternative dialer is installed:
	// RegisterDialerController reports an error once a custom dialer is in
	// place (it still appends). The inner DefaultSystemDialer runs the
	// controllers on every TCP dial and UDP ListenPacket.
	if err := internet.RegisterDialerController(xrayControl); err != nil {
		panic(err)
	}
	internet.UseAlternativeSystemDialer(lifetimeDialer{inner: &internet.DefaultSystemDialer{}})
}

// errXrayClosed is returned for a dial attempted after its instance closed.
var errXrayClosed = errors.New("xray instance closed")

// lifetimeDialer is the process-wide xray system dialer (see the file comment).
type lifetimeDialer struct {
	inner internet.SystemDialer
}

func (d lifetimeDialer) Dial(ctx context.Context, src xnet.Address, dest xnet.Destination, sockopt *internet.SocketConfig) (net.Conn, error) {
	var t *xrayConnTracker
	if inst := xcore.FromContext(ctx); inst != nil {
		t, _ = inst.GetFeature((*xrayConnTracker)(nil)).(*xrayConnTracker)
	}
	if t == nil {
		// No owning instance (xray's gRPC transport): track the socket
		// process-wide so an interface change still closes it.
		conn, err := d.dial(ctx, src, dest, sockopt)
		if err == nil {
			unownedConns.add(conn)
		}
		return conn, err
	}
	dctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(t.ctx, cancel)
	conn, err := d.dial(dctx, src, dest, sockopt)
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

// nodeAddrAttemptTimeout bounds a TCP connect to one of several resolved node
// addresses. A UDP socket cannot fail at dial time, so UDP takes the first
// address in the strategy's order, as sing-box does.
const nodeAddrAttemptTimeout = 5 * time.Second

// unownedConns tracks the sockets dialed with no owning instance; only an
// interface change (XrayBackend.InterfaceUpdated) resets it.
var unownedConns = &xrayConnTracker{conns: map[net.Conn]struct{}{}, pruneAt: minPruneAt}

// dial refuses the dial while a TUN is up without a default interface (the
// controller could not bind the socket, and xray only logs a controller
// error, so the socket would loop into the tunnel), resolves a domain server
// through the DNS settings, and dials the addresses in the resolver's order
// until one connects.
func (d lifetimeDialer) dial(ctx context.Context, src xnet.Address, dest xnet.Destination, sockopt *internet.SocketConfig) (net.Conn, error) {
	if tunBypassUnrouted() {
		return nil, errNoDefaultInterface
	}
	if !dest.Address.Family().IsDomain() {
		return d.inner.Dial(ctx, src, dest, sockopt)
	}
	addrs, err := resolveNode(ctx, dest.Address.Domain())
	if err != nil {
		return nil, err
	}
	var errs []error
	for i, a := range addrs {
		ipDest := dest
		ipDest.Address = xnet.IPAddress(a.AsSlice())
		actx, cancel := ctx, context.CancelFunc(func() {})
		if dest.Network == xnet.Network_TCP && i < len(addrs)-1 {
			// Not the last address: give up on this one early instead of
			// spending xray's 16 s connect timeout before the next.
			actx, cancel = context.WithTimeout(ctx, nodeAddrAttemptTimeout)
		}
		conn, err := d.inner.Dial(actx, src, ipDest, sockopt)
		cancel()
		if err == nil {
			return conn, nil
		}
		errs = append(errs, err)
		if ctx.Err() != nil {
			break
		}
	}
	return nil, errors.Join(errs...)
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
	if t.cancel != nil { // nil for unownedConns, which is never closed
		t.cancel()
	}
	t.mu.Lock()
	conns := t.conns
	t.conns = nil
	t.mu.Unlock()
	for c := range conns {
		_ = c.Close()
	}
	return nil
}

// reset closes the sockets open now and keeps the tracker running: after a
// default-interface change they stay bound to the old interface, so the
// transports must redial (sing-box closes its own connections the same way,
// NetworkManager.ResetNetwork).
func (t *xrayConnTracker) reset() {
	t.mu.Lock()
	if t.conns == nil {
		t.mu.Unlock()
		return
	}
	conns := t.conns
	t.conns = make(map[net.Conn]struct{}, minPruneAt)
	t.pruneAt = minPruneAt
	t.mu.Unlock()
	for c := range conns {
		_ = c.Close()
	}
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
