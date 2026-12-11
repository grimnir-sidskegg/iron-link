package engine

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/sagernet/sing/common/control"
)

// tunBypass holds the active TUN session's interface-bind control — sing-box's
// own AutoDetectInterfaceFunc, which pins a dial to the physical default
// interface (excluding our TUN, the same way sing-box keeps its own outbounds
// from looping back into the tunnel) — and a check that the monitor behind it
// currently knows a default interface. It is nil when no TUN session is up: a
// raw dial is already direct then and needs no exemption.
//
// Off Linux this is how the daemon's own dials escape an active TUN — every
// xray socket (xrayControl, via the xray dialer controller) and the probe
// dials (markControl). There is no fwmark there (see dialmark_other.go), and
// an unbound dial would be recaptured by auto_route. On Linux the SO_MARK
// fwmark is the exemption (dialmark_linux.go); the holder is still set but
// the controls ignore it.
var tunBypass atomic.Pointer[tunBind]

type tunBind struct {
	bind control.Func
	// routed reports whether the monitor has a default interface to bind
	// to; nil means "assume yes" (tests).
	routed func() bool
}

// SetTunBypass installs the interface-bind control when a TUN session starts.
// fn is sing-box's AutoDetectInterfaceFunc; nil clears the bypass. Safe for
// concurrent use.
func SetTunBypass(fn control.Func) { setTunBypass(fn, nil) }

func setTunBypass(fn control.Func, routed func() bool) {
	if fn == nil {
		tunBypass.Store(nil)
		return
	}
	tunBypass.Store(&tunBind{bind: fn, routed: routed})
}

// ClearTunBypass removes the control when the session closes (raw dials go
// back to being direct, since the TUN is gone).
func ClearTunBypass() { tunBypass.Store(nil) }

// errNoDefaultInterface refuses a daemon dial under a TUN while no physical
// default interface is known: an unbound socket would loop into the tunnel.
// sing-box fails its own dials the same way (tun.ErrNoRoute).
var errNoDefaultInterface = errors.New("no default interface to bind the dial to (TUN active)")

// tunBypassUnrouted reports whether a TUN bypass is installed but its monitor
// has no default interface right now.
func tunBypassUnrouted() bool {
	b := tunBypass.Load()
	return b != nil && b.routed != nil && !b.routed()
}

// bypassControl pins a dial to the active session's physical default interface
// when a TUN is up, else is a no-op. It is the off-Linux body of markControl.
func bypassControl(network, address string, c syscall.RawConn) error {
	if b := tunBypass.Load(); b != nil {
		return b.bind(network, address, c)
	}
	return nil
}

// probeDialer returns the net.Dialer for read-only probes that dial a possibly-
// DOMAIN target. Both legs are TUN-exempt: Control (markControl) keeps the
// CONNECTION off the tunnel, and Resolver (tunExemptResolver) keeps the DNS that
// resolves the domain off it too — without the latter the socket would be exempt
// but the IP it dials would have been picked by the tunnel's hijack-dns. For a
// literal-IP target the resolver is simply never consulted.
func probeDialer(timeout time.Duration) *net.Dialer {
	return &net.Dialer{Timeout: timeout, Control: markControl, Resolver: tunExemptResolver}
}

// TunExemptDialer is probeDialer exposed to the daemon layer: connections
// AND the DNS lookups resolving them escape an active TUN (fwmark on Linux,
// interface-bind elsewhere) and are plain direct dials when no TUN session
// is up. The update check's direct transport dials through it.
func TunExemptDialer(timeout time.Duration) *net.Dialer { return probeDialer(timeout) }

// tunExemptResolver is a Go resolver whose UDP/TCP dials to the system's
// configured DNS servers carry the TUN-exemption control (fwmark on Linux,
// interface-bind off Linux). It replaces net.DefaultResolver for the doctor's
// OS-resolver OBSERVATIONS so that, under an active TUN, they measure the REAL
// network's DNS path instead of the tunnel's hijack-dns. READ-ONLY.
//
// PreferGo forces the pure-Go resolver, so the Dial (and thus the control) is
// honoured even on a cgo build — mirroring probeUDPResolver/udpResolve.
var tunExemptResolver = &net.Resolver{
	PreferGo: true,
	Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
		d := net.Dialer{Timeout: doctorDialTimeout, Control: markControl}
		return d.DialContext(ctx, network, address)
	},
}
