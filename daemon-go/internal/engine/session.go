package engine

import (
	"errors"
	"fmt"
	"runtime"
	"sync/atomic"

	box "github.com/sagernet/sing-box"
	"github.com/sagernet/sing-box/adapter"
	C "github.com/sagernet/sing-box/constant"

	"ironlink/daemon/internal/logs"
)

// Session is a running data plane: a started sing-box (TUN + routing) plus the
// backends its member outbounds dispatch to (xray today; the seam is
// engine-agnostic). It owns the box's and every backend's lifetime.
type Session struct {
	// box is atomic because ProxyDialContext runs OUTSIDE the manager's mu
	// (the update check must not hold it across a fetch) while Close, always
	// called under mu, swaps the pointer out. Every accessor loads it once.
	box      atomic.Pointer[box.Box]
	backends []Backend
	traffic  TrafficCounter
	// resolver is the box's node-domain resolver, published in
	// sessionResolver while the session runs.
	resolver *boxResolver
	// sysDNS points the OS resolver into the TUN while the session runs
	// (macOS only; sysdns_darwin.go). nil when not attached.
	sysDNS *systemDNS
}

// StartOptions are the per-session instrumentation hooks (§6).
type StartOptions struct {
	// Logger receives the session's sing-box log lines (its level gate
	// filters them); nil = the lines are dropped.
	Logger *logs.Logger
}

// Start builds the xray instance and the sing-box from their configs, wires the
// xray-reality bridge, and Starts the box — which OPENS THE TUN DEVICE and so
// needs root / CAP_NET_ADMIN (Linux), root (macOS), or Administrator (Windows;
// sing-tun embeds wintun.dll and loads it in-memory — no driver file ships).
// On any failure it tears down whatever was already built.
//
// Build the binary with `-tags "with_gvisor,with_utls,with_clash_api,with_quic"` for the gvisor TUN stack
// the configs use (and the QUIC outbounds).
func Start(singBoxCfg, xrayCfg []byte) (*Session, error) {
	return StartWithOptions(singBoxCfg, xrayCfg, StartOptions{})
}

// StartWithOptions is Start with the §6 instrumentation hooks attached: the
// session's traffic counter is appended to the box router (every routed
// connection counted in-process), and opts.Logger receives the box's log lines.
func StartWithOptions(singBoxCfg, xrayCfg []byte, opts StartOptions) (*Session, error) {
	xinst, err := BuildXray(xrayCfg)
	if err != nil {
		return nil, fmt.Errorf("build xray: %w", err)
	}
	// One xray backend hosts this session's xray-routed node(s). The seam is
	// engine-agnostic — future engines append their own backends here.
	backends := []Backend{newXrayBackend(xinst)}
	s := &Session{backends: backends}
	b, res, err := buildBox(singBoxCfg, backends, opts.Logger)
	if err != nil {
		_ = closeBackends(backends)
		return nil, fmt.Errorf("build sing-box: %w", err)
	}
	b.Router().AppendTracker(&s.traffic)
	// A TUN session binds every daemon dial — each xray socket, the probes —
	// to the physical default interface off Linux, through sing-box's own
	// AutoDetectInterfaceFunc (Linux uses the SO_MARK fwmark instead). It is
	// installed BEFORE Start brings the TUN up so no dial slips through
	// unbound, and a dial is refused while the monitor knows no default
	// interface. A proxy-mode session installs nothing: there is no TUN to
	// escape, and binding would only bypass another VPN the user runs.
	if hasTunInbound(b) {
		installTunBypass(b.Network())
	}
	// xray node domains resolve through this session's DNS (noderesolve.go)
	// from before the TUN comes up until after it is gone: the DNS-only idle
	// resolver carries no TUN exemption. Once the box starts closing a
	// lookup fails instead.
	s.resolver = res
	if res != nil {
		res.running.Store(true)
	}
	publishSessionResolver(res)
	if err := b.Start(); err != nil {
		if res != nil {
			res.running.Store(false)
		}
		withdrawSessionResolver(res)
		ClearTunBypass()
		b.Close()
		_ = closeBackends(backends)
		return nil, fmt.Errorf("start sing-box (open TUN — needs root?): %w", err)
	}
	// With the TUN up, route the OS resolver into it so the session's DNS
	// settings apply to system lookups too. A failure leaves the session as
	// it was before this hook existed (system DNS may bypass the TUN), so it
	// is logged, not fatal.
	if hasTunInbound(b) {
		sd, err := attachSystemDNS(tunDNSAddrs(singBoxCfg))
		if err != nil {
			opts.Logger.Warnf("system DNS not routed into the TUN: %v", err)
		}
		s.sysDNS = sd
	}
	s.box.Store(b)
	return s, nil
}

// hasTunInbound reports whether the box carries a TUN inbound.
func hasTunInbound(b *box.Box) bool {
	for _, in := range b.Inbound().Inbounds() {
		if in.Type() == C.TypeTun {
			return true
		}
	}
	return false
}

// installTunBypass installs the network manager's interface-bind control (nil
// when it runs no interface monitor, which leaves dials unbound).
func installTunBypass(nm adapter.NetworkManager) {
	fn := nm.AutoDetectInterfaceFunc()
	var routed func() bool
	if runtime.GOOS != "linux" {
		if mon := nm.InterfaceMonitor(); mon != nil {
			routed = func() bool { return mon.DefaultInterface() != nil }
		}
	}
	setTunBypass(fn, routed)
}

// Traffic returns the session's cumulative routed (upload, download) bytes —
// the in-process replacement of the Clash /traffic WS (§6).
func (s *Session) Traffic() (up, down int64) {
	return s.traffic.Totals()
}

// TrafficApps returns a snapshot of the session's cumulative per-app routed
// bytes, keyed by the owning process's executable path (find_process is on; an
// empty path is the unattributed bucket). Each app's bytes are split per route
// outcome (AppBytes.ByRoute) alongside the Up/Down totals.
func (s *Session) TrafficApps() []AppBytes {
	return s.traffic.AppTotals()
}

// TrafficDestinations returns the session's per-app destination history (see
// TrafficCounter.Destinations). It is memory-only and dies with the session.
func (s *Session) TrafficDestinations(app *string, since int64) []DestinationBytes {
	return s.traffic.Destinations(app, since)
}

// Close stops the box (tearing down auto_route / the TUN device) FIRST, then
// every backend, returning any errors joined. Box-first keeps the ordering the
// single-xray session had (stop routing traffic before closing the engines it
// dispatches to).
func (s *Session) Close() error {
	if s.resolver != nil {
		s.resolver.running.Store(false)
	}
	// Release the OS resolver BEFORE the TUN goes: once the box closes, the
	// in-TUN resolver address is gone and every system lookup would hang.
	s.sysDNS.detach()
	s.sysDNS = nil
	var errs []error
	if b := s.box.Swap(nil); b != nil {
		if err := b.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close sing-box: %w", err))
		}
	}
	withdrawSessionResolver(s.resolver)
	// The bind stays until the TUN is gone (the closed monitor still answers
	// with its last default interface); from here on dials are direct.
	// Safe under the manager's at-most-one-session invariant.
	ClearTunBypass()
	for _, be := range s.backends {
		if err := be.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close %s backend: %w", be.Type(), err))
		}
	}
	s.backends = nil
	return errors.Join(errs...)
}
