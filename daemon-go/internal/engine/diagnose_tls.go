// The diagnosis tls stage — an SNI test. A plain crypto/tls ClientHello goes
// to the address the tcp stage reached with (1) the node's SNI, (2) no SNI
// and (3) each configured control SNI, concurrently. Comparing them tells a
// filter keyed on the node's SNI apart from one that blocks TLS to the
// address whatever the name. Certificates are not verified: the stage only
// asks whether a handshake survives the path. Our ClientHello is Go's, not
// the core's uTLS one, so a failure here does not gate the proxy stage.

package engine

import (
	"context"
	"crypto/tls"
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"time"

	"ironlink/daemon/internal/api"
)

// tlsVariantTimeout bounds one variant's connect + handshake.
const tlsVariantTimeout = 5 * time.Second

// tlsVariant is one ClientHello the stage sends.
type tlsVariant struct {
	sni  string
	node bool // the node's own SNI
}

func (v tlsVariant) label() string {
	if v.sni == "" {
		return "no SNI"
	}
	return "sni=" + v.sni
}

// tlsHandshakeFunc runs one handshake to addr with sni and returns the
// certificate subject the server presented.
type tlsHandshakeFunc func(ctx context.Context, addr netip.AddrPort, sni string) (subject string, err error)

// tlsHandshakeExempt is the production handshake: a TUN-exempt dial and a
// Go TLS handshake without verification.
func tlsHandshakeExempt(ctx context.Context, addr netip.AddrPort, sni string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, tlsVariantTimeout)
	defer cancel()
	raw, err := dialExempt(ctx, addr, tlsVariantTimeout)
	if err != nil {
		return "", err
	}
	defer raw.Close()
	conn := tls.Client(raw, &tls.Config{
		ServerName:         sni,
		InsecureSkipVerify: true, //nolint:gosec // reachability of the handshake only
		NextProtos:         []string{"h2", "http/1.1"},
	})
	if err := conn.HandshakeContext(ctx); err != nil {
		return "", err
	}
	defer conn.Close()
	st := conn.ConnectionState()
	if len(st.PeerCertificates) == 0 {
		return "", nil
	}
	leaf := st.PeerCertificates[0]
	if leaf.Subject.CommonName != "" {
		return leaf.Subject.CommonName, nil
	}
	if len(leaf.DNSNames) > 0 {
		return leaf.DNSNames[0], nil
	}
	return "", nil
}

// tlsVariants lists the ClientHellos to send: the node's SNI (when it has
// one), no SNI, then each control not already listed.
func tlsVariants(nodeSNI string, controls []string) []tlsVariant {
	var vs []tlsVariant
	seen := map[string]bool{}
	if nodeSNI != "" {
		vs = append(vs, tlsVariant{sni: nodeSNI, node: true})
		seen[strings.ToLower(nodeSNI)] = true
	}
	vs = append(vs, tlsVariant{})
	for _, c := range controls {
		c = strings.TrimSpace(c)
		if c == "" || seen[strings.ToLower(c)] {
			continue
		}
		seen[strings.ToLower(c)] = true
		vs = append(vs, tlsVariant{sni: c})
	}
	return vs
}

// stageTLS runs the SNI test against addr.
func stageTLS(ctx context.Context, addr netip.AddrPort, nodeSNI string, controls []string, hs tlsHandshakeFunc) StageResult {
	vs := tlsVariants(nodeSNI, controls)
	attempts := make([]Attempt, len(vs))
	var wg sync.WaitGroup
	for i, v := range vs {
		attempts[i] = Attempt{Target: v.label()}
		wg.Add(1)
		go func(at *Attempt, sni string) {
			defer wg.Done()
			start := time.Now()
			subject, err := hs(ctx, addr, sni)
			at.DurationMs = time.Since(start).Milliseconds()
			if err != nil {
				at.Status, at.Err, at.ErrKind = api.StageStatusFail, err.Error(), classifyError(err)
				return
			}
			at.Status = api.StageStatusOK
			if subject != "" {
				at.Note = "certificate: " + subject
			}
		}(&attempts[i], v.sni)
	}
	wg.Wait()
	return tlsVerdict(vs, attempts, addr)
}

// tlsVerdict is the stage's pure verdict over the variants' attempts.
func tlsVerdict(vs []tlsVariant, attempts []Attempt, addr netip.AddrPort) StageResult {
	res := StageResult{Stage: StageTLS, Attempts: attempts}
	nodeIdx := -1
	var passing []int
	for i, v := range vs {
		if v.node {
			nodeIdx = i
		}
		if attempts[i].Status == api.StageStatusOK {
			passing = append(passing, i)
		}
	}
	// The stage's duration is the headline variant's: the node's SNI, else
	// the SNI-less one.
	head := 0
	if nodeIdx >= 0 {
		head = nodeIdx
	}
	res.DurationMs = attempts[head].DurationMs

	switch {
	case attempts[head].Status == api.StageStatusOK:
		res.Status = api.StageStatusOK
		res.Detail = fmt.Sprintf("TLS handshake to %s with %s passed", addr, vs[head].label())
		if attempts[head].Note != "" {
			res.Detail += " (" + attempts[head].Note + ")"
		}
		res.Detail += "."
	case len(passing) > 0:
		// The headline variant fails while another passes: the filter is
		// keyed on the name.
		res.Status = api.StageStatusFail
		res.Err = attempts[head].Err
		other := vs[passing[0]]
		for _, i := range passing { // name a control when one passes
			if vs[i].sni != "" {
				other = vs[i]
				break
			}
		}
		passes := other.sni + " passes"
		if other.sni == "" {
			passes = "a handshake without SNI passes"
		}
		if nodeIdx >= 0 {
			res.Hint = fmt.Sprintf("The network filters this node's SNI %s; %s. Use a node with another SNI (front domain).", vs[nodeIdx].sni, passes)
		} else {
			res.Hint = fmt.Sprintf("A handshake without SNI fails while %s.", passes)
		}
		res.Detail = fmt.Sprintf("TLS to %s with %s fails.", addr, vs[head].label())
	default:
		res.Status = api.StageStatusWarn
		res.Detail = fmt.Sprintf("Every TLS handshake to %s failed.", addr)
		res.Hint = "TLS to this address is blocked regardless of SNI (or the server does not speak plain TLS on this port). " +
			"The proxy stage tests the core's own handshake."
	}
	return res
}
