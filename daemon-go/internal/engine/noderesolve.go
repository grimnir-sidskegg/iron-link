// Resolving xray node server domains through the user's DNS settings.
//
// xray carries no resolver of its own. Every compiled xray outbound dials its
// server AS-IS (no sockopt.domainStrategy), so a domain server address reaches
// the process-wide system dialer (xray_conns.go) unresolved — xray's
// transport/internet DialSystem only consults its own DNS client when a
// domainStrategy is set. The dialer resolves the name here, with sing-box's
// DNS module configured from the same settings that drive the session's own
// DNS: the server list (udp / DoT / DoH ...) and the strategy bound from
// ip_version (dnsStrategy).
//
// Which sing-box instance answers:
//   - while a session runs, its box: the lookup goes to the route's
//     default_domain_resolver — the server sing-box itself resolves native
//     node domains with (dns-bootstrap when DNS rides the tunnel; a node
//     domain must never resolve through the node). Its dials carry sing-box's
//     own TUN exemption.
//   - with no session (latency probes and diagnosis while idle), a DNS-only
//     box built from the stored settings (SetNodeDNSSource).
//
// The node diagnosis (stageTCP), the camouflage probe and the sing-box latency
// probe resolve node domains through resolveNode as well (injected as a
// nodeResolver), so they test the address the session dials.
//
// There is no fallback to a hardcoded public resolver or to the OS resolver:
// when neither source is available, or the lookup fails, the dial fails with
// an error naming the node domain, logged to the daemon log.

package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	box "github.com/sagernet/sing-box"
	"github.com/sagernet/sing-box/adapter"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/service"

	"ironlink/daemon/internal/logs"
)

// nodeLookupTimeout bounds one node-domain lookup (the dial context may be
// longer-lived: xhttp dials run on a detached context).
const nodeLookupTimeout = 10 * time.Second

// errNoNodeDNS is returned when a node domain must be resolved but no session
// runs and the daemon installed no settings source.
var errNoNodeDNS = errors.New("no DNS settings installed to resolve node domains")

// boxResolver looks names up through one sing-box instance's DNS router with
// the route's default_domain_resolver options.
type boxResolver struct {
	router adapter.DNSRouter
	opts   adapter.DNSQueryOptions
	// running is set from the moment the resolver is published (a session
	// publishes it before Box.Start: remote rule-sets download during Start
	// and may dial an xray node by domain, and sing-box's DNS transports are
	// started before that stage) until its box closes; a lookup outside that
	// span fails rather than touching a closed box.
	running atomic.Bool
}

// errBoxDNSNotRunning is a lookup on a resolver whose box is closing.
var errBoxDNSNotRunning = errors.New("the session's DNS is not running")

func (r *boxResolver) lookup(ctx context.Context, domain string) ([]netip.Addr, error) {
	if !r.running.Load() {
		return nil, errBoxDNSNotRunning
	}
	return r.router.Lookup(ctx, domain, r.opts)
}

// lookupStrategy is lookup with the record strategy overridden
// (DomainStrategyAsIS keeps the resolver's).
func (r *boxResolver) lookupStrategy(ctx context.Context, domain string, strategy C.DomainStrategy) ([]netip.Addr, error) {
	if strategy == C.DomainStrategyAsIS {
		return r.lookup(ctx, domain)
	}
	if !r.running.Load() {
		return nil, errBoxDNSNotRunning
	}
	opts := r.opts
	opts.Strategy, opts.LookupStrategy = strategy, strategy
	return r.router.Lookup(ctx, domain, opts)
}

// newBoxResolver returns the resolver of a box built on ctx (box.New registers
// its DNS router and transports in ctx's service registry). A box without a
// DNS router yields nil.
func newBoxResolver(ctx context.Context, opts option.Options) (*boxResolver, error) {
	router := service.FromContext[adapter.DNSRouter](ctx)
	if router == nil {
		return nil, nil
	}
	var resolveOpts *option.DomainResolveOptions
	if opts.Route != nil {
		resolveOpts = opts.Route.DefaultDomainResolver
	}
	q, err := dnsQueryOptions(ctx, resolveOpts)
	if err != nil {
		return nil, err
	}
	return &boxResolver{router: router, opts: q}, nil
}

// dnsQueryOptions turns route.default_domain_resolver into lookup options: no
// resolver (or no server) leaves the router's default; a named server must
// exist in the box. sing-box 1.14.9 dropped its exported helper for this
// (adapter.DNSQueryOptionsFrom); dialer.NewDNSQueryOptions falls back to the
// network manager's defaults instead, which this lookup does not want.
func dnsQueryOptions(ctx context.Context, o *option.DomainResolveOptions) (adapter.DNSQueryOptions, error) {
	if o == nil || o.Server == "" {
		return adapter.DNSQueryOptions{}, nil
	}
	transport, ok := service.FromContext[adapter.DNSTransportManager](ctx).Transport(o.Server)
	if !ok {
		return adapter.DNSQueryOptions{}, fmt.Errorf("domain resolver not found: %s", o.Server)
	}
	return adapter.DNSQueryOptions{
		Transport:              transport,
		Strategy:               C.DomainStrategy(o.Strategy),
		DisableCache:           o.DisableCache,
		DisableOptimisticCache: o.DisableOptimisticCache,
		RewriteTTL:             o.RewriteTTL,
		Timeout:                time.Duration(o.Timeout),
		ClientSubnet:           o.ClientSubnet.Build(netip.Prefix{}),
		DisableReverseMapping:  true,
	}, nil
}

// dnsServerPortForTest, when set, is the port of every server in the DNS-only
// box (the settings carry no port; tests serve DNS on an unprivileged one).
var dnsServerPortForTest int

// sessionResolver is the running session's resolver; nil when none runs.
var sessionResolver atomic.Pointer[boxResolver]

// idleDNS holds the source of the settings for lookups while no session
// runs, and the DNS-only box built from the last settings it returned.
var idleDNS struct {
	mu     sync.Mutex
	source func() (Tunables, error)
	t      Tunables
	box    *box.Box
	res    *boxResolver
}

// SetNodeDNSSource installs where node domains take their DNS settings from
// while no session runs: the daemon passes a reader of the stored settings,
// consulted at each such lookup, so a settings change applies at once
// whatever wrote it. nil removes it (lookups then fail with errNoNodeDNS).
func SetNodeDNSSource(source func() (Tunables, error)) {
	idleDNS.mu.Lock()
	idleDNS.source = source
	idleDNS.mu.Unlock()
	closeIdleResolver()
}

// closeIdleResolver closes the DNS-only box (the next idle lookup builds it
// again).
func closeIdleResolver() {
	idleDNS.mu.Lock()
	old, res := idleDNS.box, idleDNS.res
	idleDNS.box, idleDNS.res = nil, nil
	idleDNS.mu.Unlock()
	if old != nil {
		res.running.Store(false)
		_ = old.Close()
	}
}

// withdrawSessionResolver removes res as the node resolver if it still is.
func withdrawSessionResolver(res *boxResolver) {
	if res != nil {
		sessionResolver.CompareAndSwap(res, nil)
	}
}

// publishSessionResolver makes res the node resolver and closes the DNS-only
// box, atomically with respect to idleResolver: no idle box is built (or
// used) once a session's resolver is published.
func publishSessionResolver(res *boxResolver) {
	idleDNS.mu.Lock()
	sessionResolver.Store(res)
	old, oldRes := idleDNS.box, idleDNS.res
	idleDNS.box, idleDNS.res = nil, nil
	idleDNS.mu.Unlock()
	if old != nil {
		oldRes.running.Store(false)
		_ = old.Close()
	}
}

// idleResolver returns the DNS-only box's resolver for the current settings,
// (re)building the box when the DNS part of the settings changed.
func idleResolver() (*boxResolver, error) {
	idleDNS.mu.Lock()
	defer idleDNS.mu.Unlock()
	if r := sessionResolver.Load(); r != nil {
		// A session started since the caller looked (publishSessionResolver
		// takes this lock): use it, and build no idle box under it.
		return r, nil
	}
	if idleDNS.source == nil {
		return nil, errNoNodeDNS
	}
	t, err := idleDNS.source()
	if err != nil {
		return nil, fmt.Errorf("read DNS settings: %w", err)
	}
	if idleDNS.res != nil && sameNodeDNS(idleDNS.t, t) {
		return idleDNS.res, nil
	}
	if idleDNS.box != nil {
		idleDNS.res.running.Store(false)
		_ = idleDNS.box.Close()
		idleDNS.box, idleDNS.res = nil, nil
	}
	b, res, err := buildDNSOnlyBox(t)
	if err != nil {
		return nil, fmt.Errorf("build resolver from DNS settings: %w", err)
	}
	idleDNS.t, idleDNS.box, idleDNS.res = t, b, res
	return res, nil
}

// sameNodeDNS compares the settings the DNS-only box is built from.
func sameNodeDNS(a, b Tunables) bool {
	return slices.Equal(a.DNS, b.DNS) && dnsStrategy(a.DNSStrategy, a.IPVersion) == dnsStrategy(b.DNSStrategy, b.IPVersion)
}

// buildDNSOnlyBox starts a sing-box instance carrying only the settings' DNS
// block and route resolver — no inbound, so it opens nothing and needs no
// privileges. DNS-over-tunnel does not apply: there is no tunnel while idle,
// and a node domain never resolves through a node anyway (planDNS bootstrap).
func buildDNSOnlyBox(t Tunables) (*box.Box, *boxResolver, error) {
	if len(t.DNS) == 0 {
		return nil, nil, errors.New("the DNS settings list no server")
	}
	t.DNSViaTunnel = false
	dns, resolver := planDNS(t)
	if port := dnsServerPortForTest; port != 0 {
		for _, srv := range dns["servers"].([]any) {
			srv.(map[string]any)["server_port"] = port
		}
	}
	cfg, err := json.Marshal(map[string]any{
		"log":   map[string]any{"disabled": true},
		"dns":   dns,
		"route": map[string]any{"default_domain_resolver": resolver},
	})
	if err != nil {
		return nil, nil, err
	}
	b, res, err := buildBox(cfg, nil, nil)
	if err != nil {
		return nil, nil, err
	}
	if res == nil {
		b.Close()
		return nil, nil, errors.New("the DNS-only box has no DNS router")
	}
	if err := b.Start(); err != nil {
		b.Close()
		return nil, nil, err
	}
	res.running.Store(true)
	return b, res, nil
}

// resolveNode resolves an xray node's server domain: through the running
// session's sing-box when there is one, else through the DNS-only box built
// from the installed settings. The answer is ordered by the settings'
// strategy (sing-box sorts prefer_* and filters *_only). A failure is logged
// with the domain and returned.
func resolveNode(ctx context.Context, domain string) ([]netip.Addr, error) {
	return resolveNodeWith(ctx, domain, C.DomainStrategyAsIS)
}

// resolveNodeAllFamilies returns a resolver answering BOTH address families
// for a node domain, v6 first when preferV6 — the same resolver and server
// as resolveNode with the strategy overridden to prefer_*, so the diagnosis
// sees the addresses a *_only setting drops and can report them as skipped.
func resolveNodeAllFamilies(preferV6 bool) nodeResolver {
	strategy := C.DomainStrategyPreferIPv4
	if preferV6 {
		strategy = C.DomainStrategyPreferIPv6
	}
	return func(ctx context.Context, domain string) ([]netip.Addr, error) {
		return resolveNodeWith(ctx, domain, strategy)
	}
}

// resolveNodeWith is resolveNode with the lookup strategy overridden
// (DomainStrategyAsIS = the resolver's own).
func resolveNodeWith(ctx context.Context, domain string, strategy C.DomainStrategy) ([]netip.Addr, error) {
	ctx, cancel := context.WithTimeout(ctx, nodeLookupTimeout)
	defer cancel()
	r := sessionResolver.Load()
	var err error
	if r == nil {
		r, err = idleResolver()
	}
	var addrs []netip.Addr
	if err == nil {
		addrs, err = r.lookupStrategy(ctx, domain, strategy)
		if err == nil && len(addrs) == 0 {
			err = errors.New("empty answer")
		}
	}
	if err != nil {
		err = fmt.Errorf("resolve node %s: %w", domain, err)
		if lg := coreLogger.Load(); lg != nil {
			lg.Log(logs.LevelWarn, logs.SourceDaemon, err.Error())
		}
		return nil, err
	}
	return addrs, nil
}

// nodeResolver resolves a node server domain to its addresses in the DNS
// settings' strategy order. resolveNode is the daemon's; the diagnosis stages
// and probes take it as a parameter so tests can inject a fake.
type nodeResolver func(ctx context.Context, domain string) ([]netip.Addr, error)

// nodeAddrs returns a node server's addresses: a literal IP as is, a domain
// through resolve. An empty answer is an error.
func nodeAddrs(ctx context.Context, resolve nodeResolver, host string) ([]netip.Addr, error) {
	if a, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{a.Unmap()}, nil
	}
	addrs, err := resolve(ctx, host)
	if err != nil {
		return nil, err
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("resolve node %s: empty answer", host)
	}
	return addrs, nil
}

// dialNodeTCP connects to a node server TUN-exempt (markControl: own-output
// fwmark on Linux, interface-bind off Linux). A domain is resolved through
// resolve — the same DNS the session dials the node with — and the addresses
// are tried in its order, every one but the last bounded by
// nodeAddrAttemptTimeout, like the xray dialer. It returns the connection and
// the address it reached or, on a dial failure, the last address tried (zero
// when the lookup failed).
func dialNodeTCP(ctx context.Context, resolve nodeResolver, host string, port uint16, timeout time.Duration) (net.Conn, netip.AddrPort, error) {
	addrs, err := nodeAddrs(ctx, resolve, host)
	if err != nil {
		return nil, netip.AddrPort{}, err
	}
	dialer := &net.Dialer{Timeout: timeout, Control: markControl}
	var (
		msgs []string
		last netip.AddrPort
	)
	for i, a := range addrs {
		last = netip.AddrPortFrom(a, port)
		actx, cancel := ctx, context.CancelFunc(func() {})
		if i < len(addrs)-1 {
			actx, cancel = context.WithTimeout(ctx, min(timeout, nodeAddrAttemptTimeout))
		}
		conn, err := dialer.DialContext(actx, "tcp", last.String())
		cancel()
		if err == nil {
			return conn, last, nil
		}
		msgs = append(msgs, err.Error())
		if ctx.Err() != nil {
			break
		}
	}
	return nil, last, errors.New(strings.Join(msgs, "; "))
}
