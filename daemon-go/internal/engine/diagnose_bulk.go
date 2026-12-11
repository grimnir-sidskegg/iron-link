// The diagnosis proxy tunnel and bulk stage. The proxy stage opens one
// ephemeral core for the node (the same xray / sing-box instance a latency
// probe builds) and keeps it open so the bulk stage downloads through the
// SAME tunnel: a few hundred KB, watched for the stall that a handshake-only
// probe never sees — the "16 KB freeze" where the provider lets the
// handshake through and cuts real traffic.

package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"

	"ironlink/daemon/internal/api"
	"ironlink/daemon/internal/proxy"
)

// DefaultBulkURL is the bulk stage's download when the settings name none:
// 512 KiB from a CDN-fronted speed endpoint.
const DefaultBulkURL = "https://speed.cloudflare.com/__down?bytes=524288"

// The bulk stage's bounds. A stall is no progress for bulkStallTimeout; the
// whole transfer is capped at bulkBudget and bulkMaxBytes (a user URL may
// name a large file). Variables so tests can shorten them.
var (
	bulkBudget       = 15 * time.Second
	bulkStallTimeout = 5 * time.Second
)

const bulkMaxBytes = 8 << 20

// The window of the "16 KB freeze": a transfer that stalls between these
// byte counts matches the provider throttling signature.
const (
	freezeLowBytes  = 10 * 1024
	freezeHighBytes = 40 * 1024
)

// probeTunnel is an ephemeral core carrying HTTP for the diagnosis.
type probeTunnel struct {
	client *http.Client
	close  func()
}

func (t *probeTunnel) Close() {
	t.client.CloseIdleConnections()
	t.close()
}

// openProbeTunnel builds the ephemeral core for the node: xray for xray-
// routed nodes (its dials carry the process-wide TUN exemption and resolve a
// node domain through resolveNode), else a sing-box outbound (TUN-exempt
// when tunExempt, the node domain resolved through resolve).
func openProbeTunnel(ctx context.Context, p proxy.Profile, core api.CoreType, stubSuffix string, tunExempt bool, resolve nodeResolver) (*probeTunnel, error) {
	if core == api.CoreXray {
		cfg, err := CompileXrayClient(p, "@il-probe-"+stubSuffix)
		if err != nil {
			return nil, fmt.Errorf("compile probe config: %w", err)
		}
		xinst, err := BuildXray(cfg)
		if err != nil {
			return nil, fmt.Errorf("build probe instance: %w", err)
		}
		ob := &backendOutbound{typ: OutboundType, tag: "probe", nodeID: singleNodeTag, be: newXrayBackend(xinst)}
		return &probeTunnel{client: outboundClient(ob.DialContext), close: func() { xinst.Close() }}, nil
	}
	cfg, err := singBoxProbeConfig(ctx, p, tunExempt, resolve)
	if err != nil {
		return nil, err
	}
	b, err := BuildBox(cfg, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("build probe box: %w", err)
	}
	if err := b.Start(); err != nil {
		b.Close()
		return nil, fmt.Errorf("start probe box: %w", err)
	}
	ob, ok := b.Outbound().Outbound("probe")
	if !ok {
		b.Close()
		return nil, fmt.Errorf("probe outbound %q not constructed", "probe")
	}
	return &probeTunnel{client: outboundClient(ob.DialContext), close: func() { b.Close() }}, nil
}

// outboundClient is an HTTP client whose every connection is dialed through
// a core outbound.
func outboundClient(dial func(ctx context.Context, network string, dest M.Socksaddr) (net.Conn, error)) *http.Client {
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			return dial(ctx, N.NetworkTCP, M.ParseSocksaddr(addr))
		},
	}}
}

// bulkOutcome is the raw result of one bulk download.
type bulkOutcome struct {
	bytes      int64
	target     int64 // Content-Length, 0 when unknown
	elapsed    time.Duration
	status     int // HTTP status, 0 when no response
	stalled    bool
	overBudget bool
	err        error
}

// bulkDownload GETs url through client, counting bytes, and stops at EOF,
// bulkMaxBytes, a stall (no progress for bulkStallTimeout — waiting for the
// response counts) or bulkBudget.
func bulkDownload(ctx context.Context, client *http.Client, url string) bulkOutcome {
	stall := bulkStallTimeout
	ctx, cancel := context.WithTimeout(ctx, bulkBudget)
	defer cancel()

	var (
		out      bulkOutcome
		got      atomic.Int64
		lastTick atomic.Int64
		stalled  atomic.Bool
	)
	start := time.Now()
	lastTick.Store(start.UnixNano())
	done := make(chan struct{})
	defer close(done)
	go func() {
		t := time.NewTicker(stall / 10)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case now := <-t.C:
				if now.Sub(time.Unix(0, lastTick.Load())) >= stall {
					stalled.Store(true)
					cancel()
					return
				}
			}
		}
	}()

	finish := func(err error) bulkOutcome {
		out.bytes = got.Load()
		out.elapsed = time.Since(start)
		out.stalled = stalled.Load()
		if !out.stalled && err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			out.overBudget = true
			err = nil
		}
		if !out.stalled {
			out.err = err
		}
		return out
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return finish(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return finish(err)
	}
	defer resp.Body.Close()
	out.status = resp.StatusCode
	if resp.ContentLength > 0 {
		out.target = resp.ContentLength
	}
	lastTick.Store(time.Now().UnixNano())

	buf := make([]byte, 32*1024)
	for got.Load() < bulkMaxBytes {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			got.Add(int64(n))
			lastTick.Store(time.Now().UnixNano())
		}
		if rerr == io.EOF {
			return finish(nil)
		}
		if rerr != nil {
			return finish(rerr)
		}
	}
	return finish(nil)
}

// stageBulk downloads url through the tunnel's client and judges it.
func stageBulk(ctx context.Context, client *http.Client, url string, ec errorContext) StageResult {
	return bulkVerdict(bulkDownload(ctx, client, url), ec)
}

// bulkVerdict is the bulk stage's pure verdict.
func bulkVerdict(o bulkOutcome, ec errorContext) StageResult {
	res := StageResult{Stage: StageBulk, DurationMs: o.elapsed.Milliseconds()}
	rate := int64(0)
	if secs := o.elapsed.Seconds(); secs > 0 {
		rate = int64(float64(o.bytes) / secs)
	}
	res.Metrics = map[string]int64{"bytes": o.bytes, "bytes_per_sec": rate}
	if o.target > 0 {
		res.Metrics["target_bytes"] = o.target
	}
	kb := o.bytes / 1024

	switch {
	case o.stalled:
		res.Metrics["stalled_at"] = o.bytes
		res.Status = api.StageStatusFail
		res.Err = fmt.Sprintf("no progress for %s after %d bytes", bulkStallTimeout, o.bytes)
		switch {
		case o.bytes >= freezeLowBytes && o.bytes <= freezeHighBytes:
			res.Detail = fmt.Sprintf("The download froze at %d KB.", kb)
			res.Hint = "This is the \"16 KB freeze\": the handshake gets through but the provider cuts the flow after the first " +
				"kilobytes (throttling of the node's address or its hosting network). Use a node on another network or address."
		case o.bytes == 0:
			res.Detail = "No data arrived through the tunnel."
			res.Hint = "The tunnel opened but the download got no answer: the node cannot reach the test URL, " +
				"or the path cuts the flow right after the handshake."
		default:
			res.Detail = fmt.Sprintf("The download stopped at %d KB.", kb)
			res.Hint = "The transfer froze mid-way: the path cuts long flows to this node, or the node is overloaded."
		}
	case o.err != nil && o.bytes == 0 && o.status == 0:
		res.Status = api.StageStatusFail
		res.Err = o.err.Error()
		res.Detail = "The download through the tunnel failed."
		res.Hint = catalogHint(res.Err, ec)
	case o.err != nil:
		res.Status = api.StageStatusFail
		res.Err = o.err.Error()
		res.Detail = fmt.Sprintf("The download broke after %d KB.", kb)
		res.Hint = catalogHint(res.Err, ec)
		if res.Hint == "" {
			res.Hint = "The transfer was cut mid-way: the path or the node drops long flows."
		}
	case o.status >= 400:
		res.Status = api.StageStatusWarn
		res.Detail = fmt.Sprintf("The test URL answered HTTP %d (%d KB).", o.status, kb)
		res.Hint = "The tunnel carries traffic, but the test URL refused the download, so the speed was not measured. " +
			"Set another bulk URL in the diagnostics settings."
	case o.overBudget:
		res.Status = api.StageStatusWarn
		res.Detail = fmt.Sprintf("Only %d KB in %s (%s).", kb, bulkBudget, formatRate(rate))
		res.Hint = "The node works but is very slow: the path throttles it, or the node is overloaded."
	default:
		res.Status = api.StageStatusOK
		res.Detail = fmt.Sprintf("Downloaded %d KB in %d ms (%s).", kb, res.DurationMs, formatRate(rate))
	}
	return res
}

// formatRate renders bytes/s as MB/s or KB/s.
func formatRate(bps int64) string {
	if bps >= 1<<20 {
		return fmt.Sprintf("%.2f MB/s", float64(bps)/(1<<20))
	}
	return fmt.Sprintf("%d KB/s", bps/1024)
}
