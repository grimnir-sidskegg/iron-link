// The diagnosis tcp stage: a TUN-exempt connect to EVERY address of the node
// (not just until the first success), each recorded as an attempt, then
// repeated connects to the winning address to expose per-flow blocking.

package engine

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	"ironlink/daemon/internal/api"
)

// tcpAttemptTimeout bounds one address's connect; tcpRepeatTimeout one of
// the repeated connects to the winner (it already answered once).
const (
	tcpAttemptTimeout = 5 * time.Second
	tcpRepeatTimeout  = 4 * time.Second
	// tcpRepeats is how many more connects go to the winning address after
	// the first success: tries = 1 + tcpRepeats.
	tcpRepeats = 4
)

// Address family labels (api.StageAttempt.Family).
const (
	familyV4 = "ipv4"
	familyV6 = "ipv6"
)

func addrFamily(a netip.Addr) string {
	if a.Unmap().Is4() {
		return familyV4
	}
	return familyV6
}

// FamilyPolicy is which address families the settings let the node be
// dialed over. A non-empty NoIPv4 / NoIPv6 excludes the family with that
// note; PreferIPv6 orders a domain's addresses v6 first. The zero value
// allows both, v4 first.
type FamilyPolicy struct {
	NoIPv4, NoIPv6 string
	PreferIPv6     bool
}

// NodeFamilyPolicy derives the policy from the stored settings: the
// effective DNS strategy (ip_version v4 / v6 pins *_only over dns.strategy,
// see dnsStrategy) is what the node-domain resolver applies, so the families
// it drops are the ones the session never dials.
func NodeFamilyPolicy(ipVersion, strategy string) FamilyPolicy {
	var p FamilyPolicy
	eff := dnsStrategy(strategy, ipVersion)
	source := "dns strategy " + eff
	if ipVersion == "v4" || ipVersion == "v6" {
		source = "ip_version " + ipVersion
	}
	switch eff {
	case "ipv4_only":
		p.NoIPv6 = "IPv6 disabled in settings (" + source + ")"
	case "ipv6_only":
		p.NoIPv4 = "IPv4 disabled in settings (" + source + ")"
		p.PreferIPv6 = true
	case "prefer_ipv6":
		p.PreferIPv6 = true
	}
	return p
}

func (p FamilyPolicy) excluded(family string) string {
	if family == familyV4 {
		return p.NoIPv4
	}
	return p.NoIPv6
}

// deviceFamilies reports which address families this device can route —
// TUN-exempt, so a live TUN's routes do not count. A UDP "connect" sends no
// packet: it only asks the kernel for a route to a public address of the
// family, and a family without one fails with ENETUNREACH (or has no source
// address to bind). When neither family looks routable the probe itself is
// suspect, so both are reported usable rather than skipping every address.
func deviceFamilies(ctx context.Context) (v4, v6 bool) {
	v4 = udpRoutable(ctx, "udp4", doctorV4Targets[0])
	v6 = udpRoutable(ctx, "udp6", doctorV6Targets[0])
	if !v4 && !v6 {
		return true, true
	}
	return v4, v6
}

func udpRoutable(ctx context.Context, network, addr string) bool {
	d := &net.Dialer{Timeout: time.Second, Control: markControl}
	c, err := d.DialContext(ctx, network, addr)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// tcpDialFunc dials one address (TUN-exempt in production).
type tcpDialFunc func(ctx context.Context, addr netip.AddrPort, timeout time.Duration) (net.Conn, error)

func dialExempt(ctx context.Context, addr netip.AddrPort, timeout time.Duration) (net.Conn, error) {
	d := &net.Dialer{Timeout: timeout, Control: markControl}
	return d.DialContext(ctx, "tcp", addr.String())
}

// tcpDeps are the tcp stage's seams (tests inject fakes).
type tcpDeps struct {
	resolve  nodeResolver
	families func(ctx context.Context) (v4, v6 bool)
	dial     tcpDialFunc
}

// stageTCP connects to every address of the node concurrently, in the
// resolver's order, and returns the stage plus the winning address — the
// first address in that order that connected (what the session's own dial
// would use). A domain resolves through deps.resolve with BOTH families;
// addresses of a family the settings exclude, or the device cannot route,
// are recorded as skipped. A literal address is dialed whatever the
// settings say (the session dials it as is), but still needs a route.
func stageTCP(ctx context.Context, host string, port uint16, policy FamilyPolicy, deps tcpDeps) (StageResult, netip.AddrPort) {
	res := StageResult{Stage: StageTCP}

	literal := false
	if _, err := netip.ParseAddr(host); err == nil {
		literal = true
	}
	addrs, err := nodeAddrs(ctx, deps.resolve, host)
	if err != nil {
		res.Status = api.StageStatusFail
		res.Err = err.Error()
		res.Hint = kindHint(errKindDNS)
		res.Attempts = []Attempt{{Target: host, Status: api.StageStatusFail, Err: err.Error(), ErrKind: errKindDNS}}
		return res, netip.AddrPort{}
	}

	v4ok, v6ok := deps.families(ctx)
	attempts := make([]Attempt, len(addrs))
	var wg sync.WaitGroup
	for i, a := range addrs {
		ap := netip.AddrPortFrom(a.Unmap(), port)
		fam := addrFamily(a)
		attempts[i] = Attempt{Target: ap.String(), Family: fam}
		if note := policy.excluded(fam); note != "" && !literal {
			attempts[i].Status, attempts[i].Note = api.StageStatusSkipped, note
			continue
		}
		if (fam == familyV4 && !v4ok) || (fam == familyV6 && !v6ok) {
			attempts[i].Status = api.StageStatusSkipped
			attempts[i].Note = fmt.Sprintf("this device has no %s route", familyLabel(fam))
			continue
		}
		wg.Add(1)
		go func(at *Attempt) {
			defer wg.Done()
			start := time.Now()
			conn, err := deps.dial(ctx, ap, tcpAttemptTimeout)
			at.DurationMs = time.Since(start).Milliseconds()
			if err != nil {
				at.Status, at.Err, at.ErrKind = api.StageStatusFail, err.Error(), classifyError(err)
				return
			}
			conn.Close()
			at.Status = api.StageStatusOK
		}(&attempts[i])
	}
	wg.Wait()
	res.Attempts = attempts

	return tcpVerdict(ctx, res, deps.dial)
}

// tcpVerdict picks the winner from the attempts, runs the repeated connects
// and sets the stage status.
func tcpVerdict(ctx context.Context, res StageResult, dial tcpDialFunc) (StageResult, netip.AddrPort) {
	win := -1
	var failed, skipped []Attempt
	for i, at := range res.Attempts {
		switch at.Status {
		case api.StageStatusOK:
			if win < 0 {
				win = i
			}
		case api.StageStatusFail:
			failed = append(failed, at)
		default:
			skipped = append(skipped, at)
		}
	}

	if win < 0 {
		res.Status = api.StageStatusFail
		if len(failed) == 0 {
			// Every address was skipped.
			res.Err = "no address of the node can be dialed"
			res.Hint = skippedHint(skipped)
			return res, netip.AddrPort{}
		}
		msgs := make([]string, len(failed))
		for i, f := range failed {
			msgs[i] = f.Target + ": " + f.Err
		}
		res.Err = strings.Join(msgs, "; ")
		res.Hint = kindHint(failed[0].ErrKind)
		if res.Hint == "" {
			res.Hint = "The server could not be reached; see the attempts."
		}
		return res, netip.AddrPort{}
	}

	winner := res.Attempts[win]
	wap := netip.MustParseAddrPort(winner.Target)
	res.DurationMs = winner.DurationMs

	// Repeated connects to the winner: a range blocked per flow lets some
	// connections through and drops others.
	var (
		mu sync.Mutex
		ok = int64(1)
		wg sync.WaitGroup
	)
	for range tcpRepeats {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conn, err := dial(ctx, wap, tcpRepeatTimeout)
			if err != nil {
				return
			}
			conn.Close()
			mu.Lock()
			ok++
			mu.Unlock()
		}()
	}
	wg.Wait()
	tries := int64(1 + tcpRepeats)
	res.Metrics = map[string]int64{"successes": ok, "tries": tries}

	res.Status = api.StageStatusOK
	res.Detail = fmt.Sprintf("Connected to %s in %d ms; %d/%d repeated connects succeeded.", winner.Target, winner.DurationMs, ok, tries)
	switch {
	case ok < tries:
		res.Status = api.StageStatusWarn
		res.Hint = fmt.Sprintf("%d of %d connects to %s failed: the path drops some flows and not others "+
			"(per-flow blocking of a partially filtered range), or the server is overloaded. Expect stalls and retries.",
			tries-ok, tries, winner.Target)
	case win > 0 && hasFailBefore(res.Attempts[:win]):
		// An earlier address in the session's order fails: the session tries
		// it first and pays a timeout before falling back.
		first := firstFail(res.Attempts[:win])
		res.Status = api.StageStatusWarn
		res.Hint = fmt.Sprintf("%s does not connect (%s); the session tries it first and only then falls back to %s.",
			first.Target, first.ErrKind, winner.Target)
		if first.Family != winner.Family {
			res.Hint += fmt.Sprintf(" Prefer %s in the DNS strategy setting to skip the delay.", familyLabel(winner.Family))
		}
	}
	return res, wap
}

func hasFailBefore(ats []Attempt) bool { return firstFail(ats) != nil }

func firstFail(ats []Attempt) *Attempt {
	for i := range ats {
		if ats[i].Status == api.StageStatusFail {
			return &ats[i]
		}
	}
	return nil
}

// skippedHint explains a tcp stage where no address could be tried.
func skippedHint(skipped []Attempt) string {
	if len(skipped) == 0 {
		return ""
	}
	fam := familyLabel(skipped[0].Family)
	if strings.Contains(skipped[0].Note, "settings") {
		return fmt.Sprintf("The node only has %s addresses and the settings exclude %s: change ip_version / the DNS strategy, or use another node.", fam, fam)
	}
	return fmt.Sprintf("The node only has %s addresses and this device has no %s connectivity: use a node with an address of the other family.", fam, fam)
}

func familyLabel(f string) string {
	if f == familyV6 {
		return "IPv6"
	}
	return "IPv4"
}
