// The doctor's clock check: the device clock against the Date header of an
// HTTPS response. REALITY, TLS certificate validity and Hysteria all break
// when the clock is off by minutes.
//
// The reference is fetched DIRECT and TUN-exempt (probeDialer), never through
// the tunnel: a skewed clock is exactly what can keep the node's handshake
// from completing, so the reference must not depend on a working node. The
// certificate is not verified for the same reason — a skewed clock fails
// validity checks — and the Date header is only a time reading, not trusted
// content. Several well-known hosts are asked at once; the first answer wins.

package engine

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"strings"
	"time"
)

// clockReferenceHosts answer HTTPS with a Date header on any path.
var clockReferenceHosts = []string{"www.google.com", "www.cloudflare.com", "www.apple.com"}

// clockProbeTimeout bounds the whole clock check.
const clockProbeTimeout = 6 * time.Second

// ClockReport is the clock check's measurement. Offset is local minus
// reference (positive = the device clock is ahead).
type ClockReport struct {
	Host   string
	Offset time.Duration
	RTT    time.Duration
	Err    string // every reference failed ("" on success)
}

// ProbeClock measures the device clock's offset against the first
// reference host that answers.
func ProbeClock(ctx context.Context) ClockReport {
	ctx, cancel := context.WithTimeout(ctx, clockProbeTimeout)
	defer cancel()
	client := &http.Client{
		Transport: &http.Transport{
			DialContext:       probeDialer(clockProbeTimeout).DialContext,
			TLSClientConfig:   &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // a time reading only
			DisableKeepAlives: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	defer client.CloseIdleConnections()
	return probeClockHosts(ctx, client, "https://", clockReferenceHosts)
}

// probeClockHosts asks every host concurrently (scheme + host + "/") and
// returns the first good reading.
func probeClockHosts(ctx context.Context, client *http.Client, scheme string, hosts []string) ClockReport {
	results := make(chan ClockReport, len(hosts))
	for _, h := range hosts {
		go func(host string) { results <- clockReading(ctx, client, scheme, host) }(h)
	}
	var errs []string
	for range hosts {
		r := <-results
		if r.Err == "" {
			return r
		}
		errs = append(errs, r.Host+": "+r.Err)
	}
	return ClockReport{Err: strings.Join(errs, "; ")}
}

func clockReading(ctx context.Context, client *http.Client, scheme, host string) ClockReport {
	r := ClockReport{Host: host}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, scheme+host+"/", nil)
	if err != nil {
		r.Err = err.Error()
		return r
	}
	start := time.Now()
	resp, err := client.Do(req)
	end := time.Now()
	if err != nil {
		r.Err = err.Error()
		return r
	}
	resp.Body.Close()
	date, err := http.ParseTime(resp.Header.Get("Date"))
	if err != nil {
		r.Err = errors.New("no usable Date header").Error()
		return r
	}
	r.RTT = end.Sub(start)
	r.Offset = clockOffset(start, end, date)
	return r
}

// clockOffset is local minus reference time: the server stamped Date
// (truncated to the second, so +500 ms on average) somewhere inside the
// round trip, taken as its midpoint.
func clockOffset(start, end, date time.Time) time.Duration {
	mid := start.Add(end.Sub(start) / 2)
	return mid.Sub(date.Add(500 * time.Millisecond)).Round(time.Second)
}
