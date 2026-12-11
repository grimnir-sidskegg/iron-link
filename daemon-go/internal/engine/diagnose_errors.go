// Diagnosis error handling: the error_kind classification of a raw dial /
// handshake error, and the catalog that maps known core error texts to a
// likely cause and what to do (the stage's hint).

package engine

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"syscall"

	"ironlink/daemon/internal/api"
)

// Error kinds (api.StageAttempt.ErrorKind).
const (
	errKindRefused     = "refused"
	errKindTimeout     = "timeout"
	errKindReset       = "reset"
	errKindUnreachable = "unreachable"
	errKindEOF         = "eof"
	errKindTLSAlert    = "tls_alert"
	errKindDNS         = "dns"
	errKindOther       = "other"
)

// classifyError names the kind of a dial / handshake failure. The typed
// checks come first (errno, net.Error timeouts, TLS alerts, DNS errors); the
// message fallback covers errors that crossed a core boundary as text and
// Windows, whose socket errnos are not the POSIX constants.
func classifyError(err error) string {
	if err == nil {
		return ""
	}
	var alert tls.AlertError
	var dnsErr *net.DNSError
	var ne net.Error
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return errKindRefused
	case errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.ECONNABORTED), errors.Is(err, syscall.EPIPE):
		return errKindReset
	case errors.Is(err, syscall.ENETUNREACH), errors.Is(err, syscall.EHOSTUNREACH):
		return errKindUnreachable
	case errors.Is(err, syscall.ETIMEDOUT), errors.Is(err, os.ErrDeadlineExceeded),
		errors.Is(err, context.DeadlineExceeded):
		return errKindTimeout
	case errors.As(err, &alert):
		return errKindTLSAlert
	case errors.As(err, &dnsErr):
		return errKindDNS
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return errKindEOF
	case errors.As(err, &ne) && ne.Timeout():
		return errKindTimeout
	}
	return classifyMessage(err.Error())
}

// classifyMessage is classifyError's text fallback.
func classifyMessage(msg string) string {
	m := strings.ToLower(msg)
	switch {
	case strings.Contains(m, "connection refused"), strings.Contains(m, "actively refused"):
		return errKindRefused
	case strings.Contains(m, "connection reset"), strings.Contains(m, "forcibly closed"),
		strings.Contains(m, "broken pipe"), strings.Contains(m, "connection aborted"):
		return errKindReset
	case strings.Contains(m, "network is unreachable"), strings.Contains(m, "no route to host"),
		strings.Contains(m, "host is unreachable"), strings.Contains(m, "unreachable network"),
		strings.Contains(m, "unreachable host"):
		return errKindUnreachable
	case strings.Contains(m, "timeout"), strings.Contains(m, "timed out"),
		strings.Contains(m, "deadline exceeded"), strings.Contains(m, "failed to respond"):
		return errKindTimeout
	case strings.Contains(m, "remote error: tls"), strings.Contains(m, "tls: alert"):
		return errKindTLSAlert
	case strings.Contains(m, "no such host"), strings.Contains(m, "resolve node"),
		strings.Contains(m, "lookup "):
		return errKindDNS
	case strings.HasSuffix(m, "eof"), strings.Contains(m, "unexpected eof"):
		return errKindEOF
	}
	return errKindOther
}

// kindHint is the hint for a raw TCP connect failure of the given kind.
func kindHint(kind string) string {
	switch kind {
	case errKindRefused:
		return "The server answered but nothing listens on the port: the node's server is down or the port is wrong."
	case errKindTimeout:
		return "No answer: the path drops packets to this address (blocked IP or port) or the server is down."
	case errKindReset:
		return "The connection was reset: a filter on the path or the server's firewall rejects it."
	case errKindUnreachable:
		return "No route to the address: this network cannot reach it (no route for this address family, or a blocked range)."
	case errKindDNS:
		return "The node's domain did not resolve through the DNS settings: check the DNS servers in settings or the node's address."
	}
	return ""
}

// errorPattern is one catalog entry: a known raw error text and its hint.
// The entry applies when any needle occurs in the lower-cased error and the
// entry's condition (if any) holds for the node.
type errorPattern struct {
	id      string
	needles []string
	// when, if set, narrows the entry (the core and whether the node is
	// REALITY).
	when func(c errorContext) bool
	hint string
}

// errorContext is what a catalog entry may condition on.
type errorContext struct {
	core     api.CoreType
	reality  bool
	hysteria bool
}

// errorCatalog maps known raw core errors to a likely cause. The first
// matching entry wins, so specific texts precede generic ones (a REALITY
// rejection that surfaces as a closed pipe before the generic reset entry).
var errorCatalog = []errorPattern{
	{
		id:      "xray_plain_public",
		needles: []string{"without tls or other encryption is prohibited", "trojan without tls is prohibited"},
		hint: "xray refuses a VLESS/Trojan node without TLS, REALITY or VLESS encryption whose server is a public address. " +
			"Pin the node to sing-box, or enable TLS/REALITY on the server.",
	},
	{
		id:      "xray_reality_real_cert",
		needles: []string{"processed invalid connection", "received real certificate"},
		hint: "The server answered with a real certificate instead of completing REALITY: the public key (pbk) or short id (sid) is wrong, " +
			"the server is not a REALITY server, or its minimum client version refuses this client. Re-import the node from its source.",
	},
	{
		id:      "singbox_reality_gate",
		needles: []string{"reality verification failed", "read/write on closed pipe"},
		when:    func(c errorContext) bool { return c.core == api.CoreSingBox && c.reality },
		hint: "The server did not accept sing-box's REALITY handshake. Servers on xray 26.7.28 or later refuse sing-box's REALITY client " +
			"by default (minimum client version); pin the node to xray. A wrong public key or short id gives the same result.",
	},
	{
		id:      "hysteria_auth",
		needles: []string{"authentication failed, status code", "auth failed code"},
		hint:    "The Hysteria server rejected the password: the node's password is wrong or the account is disabled or expired.",
	},
	{
		// xray's hysteria client reports a rejected password, a failed pin or
		// a QUIC handshake that never completed as one closed pipe, without
		// the server's status code.
		id:      "xray_hysteria_closed",
		needles: []string{"read/write on closed pipe"},
		when:    func(c errorContext) bool { return c.core == api.CoreXray && c.hysteria },
		hint: "xray's Hysteria handshake did not complete: the password or certificate pin is wrong, or the server's UDP port " +
			"is unreachable from this network. Run the node on sing-box to see the server's own answer.",
	},
	{
		id:      "cert_pin_mismatch",
		needles: []string{"pinnedpeercertsha256", "pinned ca", "certificate pin", "pin mismatch"},
		hint: "The server's certificate does not match the pinned SHA-256: the server changed its certificate, " +
			"or something on the path intercepts TLS. Update the node from its source.",
	},
	{
		id: "cert_verify",
		needles: []string{"x509:", "certificate signed by unknown authority", "failed to verify certificate",
			"peer cert is invalid", "certificate is valid for", "certificate has expired"},
		hint: "Certificate verification failed: the SNI does not match the server's certificate, the server uses a self-signed certificate " +
			"without a pin or insecure flag, the device clock is wrong, or something on the path intercepts TLS.",
	},
	{
		id:      "reset",
		needles: []string{"connection reset", "forcibly closed", "broken pipe"},
		hint:    "The connection was reset during the handshake: typical of DPI on this path, or the server dropping a client it does not accept.",
	},
	{
		id:      "timeout",
		needles: []string{"i/o timeout", "context deadline exceeded", "deadline exceeded", "timeout: no recent network activity", "handshake timeout", "timed out"},
		hint: "No answer in time: the path drops the traffic after the connect (DPI or a firewall), " +
			"the server is overloaded or down, or the transport settings do not match the server.",
	},
	{
		id:      "eof",
		needles: []string{"unexpected eof", "eof"},
		hint: "The server closed the connection during the handshake: wrong credentials (UUID / password), " +
			"a transport or protocol mismatch, or a filter cutting the flow.",
	},
	{
		id:      "dns",
		needles: []string{"resolve node", "no such host"},
		hint:    "The node's domain did not resolve through the DNS settings: check the DNS servers in settings or the node's address.",
	},
}

// catalogHint returns the hint for a raw error, "" when no entry matches.
func catalogHint(err string, c errorContext) string {
	if p := matchCatalog(err, c); p != nil {
		return p.hint
	}
	return ""
}

// matchCatalog returns the first catalog entry matching err, or nil.
func matchCatalog(err string, c errorContext) *errorPattern {
	m := strings.ToLower(err)
	for i := range errorCatalog {
		p := &errorCatalog[i]
		if p.when != nil && !p.when(c) {
			continue
		}
		for _, n := range p.needles {
			if strings.Contains(m, n) {
				return p
			}
		}
	}
	return nil
}
