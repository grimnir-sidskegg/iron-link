// Package redact strips credentials from URLs before they reach a log line, a
// persisted error or a reply message. A subscription URL carries its access
// token in the path or query, a share link its credentials in the userinfo;
// what stays is the scheme and the host (and port) — enough to tell which
// provider failed.
package redact

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// elided marks the removed part of a redacted URL.
const elided = "/…"

// URL redacts one URL to scheme://host[:port], with "/…" appended when
// anything (userinfo, path, query, fragment) was removed. A string that does
// not parse as a URL with a host is replaced entirely.
func URL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "(redacted URL)"
	}
	out := u.Scheme + "://" + u.Host
	if u.User != nil || (u.Path != "" && u.Path != "/") || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		out += elided
	}
	return out
}

// quotedURLRE finds a Go-quoted URL ("..." with backslash escapes) — the
// form *url.Error renders (%q), which may hold spaces or escaped quotes, so
// it is matched up to its closing quote rather than the first space.
var quotedURLRE = regexp.MustCompile(`"[A-Za-z][A-Za-z0-9+.\-]*://(?:[^"\\]|\\.)*"`)

// urlRE finds bare URL-shaped substrings: a scheme, "://", then everything
// up to whitespace or a quote.
var urlRE = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.\-]*://[^\s"'<>` + "`" + `]+`)

// Text redacts every URL inside s (error messages that embed one), quoted
// ones first. Redacting is idempotent: an already redacted URL stays as is,
// so values persisted before redaction existed can be redacted on read.
func Text(s string) string {
	if !strings.Contains(s, "://") {
		return s
	}
	s = quotedURLRE.ReplaceAllStringFunc(s, func(m string) string {
		inner, err := strconv.Unquote(m)
		if err != nil {
			inner = m[1 : len(m)-1]
		}
		return `"` + URL(inner) + `"`
	})
	return urlRE.ReplaceAllStringFunc(s, func(m string) string {
		// Keep sentence punctuation that the match swallowed.
		trail := ""
		for len(m) > 0 && strings.ContainsRune(".,;:)]}", rune(m[len(m)-1])) {
			trail = m[len(m)-1:] + trail
			m = m[:len(m)-1]
		}
		return URL(m) + trail
	})
}

// Error is an error whose message has every URL redacted; it still unwraps
// to the original (errors.Is on context cancellation keeps working).
type Error struct {
	msg   string
	cause error
}

func (e *Error) Error() string { return e.msg }
func (e *Error) Unwrap() error { return e.cause }

// Err wraps err with its message redacted (nil stays nil).
func Err(err error) error {
	if err == nil {
		return nil
	}
	return &Error{msg: Text(err.Error()), cause: err}
}
