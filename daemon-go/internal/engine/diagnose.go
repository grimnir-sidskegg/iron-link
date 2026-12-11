// Staged node diagnosis (GO_DAEMON_PLAN.md §7 G5) — a ladder of typed stages
// that attributes a failure to WHERE it happens:
//
//	config — the node's outbound is constructed in its core without dialing:
//	         a broken definition (key size, cipher, missing REALITY keys).
//	tcp    — a TUN-exempt TCP connect to every address of the node, then
//	         repeated connects to the winner (per-flow blocking shows as a
//	         partial success). QUIC nodes have no TCP front: skipped.
//	tls    — an SNI test against the tcp winner (diagnose_tls.go): TLS and
//	         REALITY nodes over TCP only.
//	proxy  — the full round trip THROUGH the node's core: protocol
//	         handshake + HTTP first byte. xray's dial is lazy, so the
//	         handshake and the first byte are one round trip and not
//	         separable from outside the core.
//	bulk   — a download through the same tunnel, watched for stalls
//	         (diagnose_bulk.go).
//
// Stages are gated: a stage whose prerequisite failed, or which does not
// apply to the node, is reported as skipped with the reason and never runs.
// A tls failure does NOT gate proxy: our Go ClientHello may be filtered where
// the core's uTLS one passes.

package engine

import (
	"context"
	"fmt"
	"net/netip"
	"strings"
	"time"

	"ironlink/daemon/internal/api"
	"ironlink/daemon/internal/proxy"
)

// Stage names one diagnosis step.
type Stage string

const (
	StageConfig Stage = "config"
	StageTCP    Stage = "tcp"
	StageTLS    Stage = "tls"
	StageProxy  Stage = "proxy"
	StageBulk   Stage = "bulk"
)

// Attempt is one try inside a stage (api.StageAttempt).
type Attempt struct {
	Target     string
	Family     string
	Status     string
	DurationMs int64
	Err        string
	ErrKind    string
	Note       string
}

// StageResult is one stage's outcome. Status is api.StageStatus*; OK is
// derived from it (ok or warn).
type StageResult struct {
	Stage      Stage
	Status     string
	OK         bool
	DurationMs int64
	// Err is the raw failure ("" unless the stage failed).
	Err      string
	Detail   string
	Hint     string
	Attempts []Attempt
	Metrics  map[string]int64
}

// Diagnosis is the ordered stage results plus the verdict. OK is true when
// no stage failed; FailedStage names the first failure (empty when OK).
// Verdict is the one-line headline; Core the core the tunnel ran through.
type Diagnosis struct {
	Stages      []StageResult
	OK          bool
	FailedStage Stage
	Verdict     string
	Core        api.CoreType
}

// DiagnoseOptions parameterize one diagnosis.
type DiagnoseOptions struct {
	// StubSuffix names the ephemeral xray instance's abstract stub socket;
	// unique among concurrent diagnoses.
	StubSuffix string
	// URL is the proxy stage's probe target (ProbeURL by default).
	URL string
	// TunExempt marks the sing-box tunnel's dials under a live TUN (see
	// ProbeLatencySingBox).
	TunExempt bool
	// Families is which address families the settings allow
	// (NodeFamilyPolicy).
	Families FamilyPolicy
	// ControlSNIs are the tls stage's control names.
	ControlSNIs []string
	// BulkURL is the bulk stage's download ("" = DefaultBulkURL).
	BulkURL string
	// NoBulk reports the bulk stage as skipped instead of running it (the
	// all-nodes sweep, where a download per node is too heavy).
	NoBulk bool
}

// diagDeps are the diagnosis's network seams (tests inject fakes).
type diagDeps struct {
	// resolveAll resolves a node domain to BOTH families in the settings'
	// preference order (the tcp stage filters and reports).
	resolveAll nodeResolver
	// resolve is the session's node resolver (the sing-box tunnel).
	resolve  nodeResolver
	families func(ctx context.Context) (v4, v6 bool)
	dial     tcpDialFunc
	tls      tlsHandshakeFunc
}

// DiagnoseNode runs the staged diagnosis for one node through core — the
// core the live session would dial it with. A node domain resolves through
// the DNS settings (resolveNode), as the session's own dial of the node does.
func DiagnoseNode(ctx context.Context, p proxy.Profile, core api.CoreType, opts DiagnoseOptions) Diagnosis {
	return diagnoseNode(ctx, p, core, opts, diagDeps{
		resolveAll: resolveNodeAllFamilies(opts.Families.PreferIPv6),
		resolve:    resolveNode,
		families:   deviceFamilies,
		dial:       dialExempt,
		tls:        tlsHandshakeExempt,
	})
}

func skippedStage(s Stage, why string) StageResult {
	return StageResult{Stage: s, Status: api.StageStatusSkipped, Detail: why}
}

func diagnoseNode(ctx context.Context, p proxy.Profile, core api.CoreType, opts DiagnoseOptions, deps diagDeps) Diagnosis {
	d := Diagnosis{Core: core}
	ec := errorContext{core: core, reality: isReality(p), hysteria: p.ServerNetwork() == "udp"}

	// config first: a structurally invalid node can never dial, so name
	// THAT instead of a downstream network failure.
	cfg := stageConfig(p, core, ec)
	d.Stages = append(d.Stages, cfg)
	if cfg.Status != api.StageStatusOK {
		for _, s := range []Stage{StageTCP, StageTLS, StageProxy, StageBulk} {
			d.Stages = append(d.Stages, skippedStage(s, "the node's configuration is invalid"))
		}
		return finishDiagnosis(d)
	}

	// tcp
	tcpOK := true
	var winner netip.AddrPort
	if p.ServerNetwork() != "tcp" {
		d.Stages = append(d.Stages, skippedStage(StageTCP, "QUIC node: there is no TCP front; the proxy stage tests reachability"))
	} else {
		tcp, w := stageTCP(ctx, p.ServerAddress(), p.ServerPort(), opts.Families, tcpDeps{
			resolve: deps.resolveAll, families: deps.families, dial: deps.dial,
		})
		finishStage(&tcp)
		d.Stages = append(d.Stages, tcp)
		tcpOK, winner = tcp.OK, w
	}

	// tls
	switch {
	case p.ServerNetwork() != "tcp":
		d.Stages = append(d.Stages, skippedStage(StageTLS, "QUIC node: its TLS runs inside QUIC"))
	case !HasCamouflage(p):
		d.Stages = append(d.Stages, skippedStage(StageTLS, "the node has no TLS or REALITY layer"))
	case !tcpOK:
		d.Stages = append(d.Stages, skippedStage(StageTLS, "the tcp stage failed"))
	default:
		sni, _ := p.CamouflageSNI()
		if sni == "" {
			// No explicit SNI: the core sends the server's domain.
			if _, err := netip.ParseAddr(p.ServerAddress()); err != nil {
				sni = p.ServerAddress()
			}
		}
		tls := stageTLS(ctx, winner, sni, opts.ControlSNIs, deps.tls)
		finishStage(&tls)
		d.Stages = append(d.Stages, tls)
	}

	// proxy
	if !tcpOK {
		d.Stages = append(d.Stages,
			skippedStage(StageProxy, "the tcp stage failed"),
			skippedStage(StageBulk, "the tcp stage failed"))
		return finishDiagnosis(d)
	}
	url := opts.URL
	if url == "" {
		url = ProbeURL
	}
	px, tun := stageProxy(ctx, p, core, opts.StubSuffix, url, opts.TunExempt, deps.resolve, ec)
	finishStage(&px)
	d.Stages = append(d.Stages, px)
	if px.Status == api.StageStatusOK {
		downgradeTLSFailure(d.Stages)
	}
	if tun == nil {
		d.Stages = append(d.Stages, skippedStage(StageBulk, "the proxy stage failed"))
		return finishDiagnosis(d)
	}
	defer tun.Close()

	// bulk
	if opts.NoBulk {
		d.Stages = append(d.Stages, skippedStage(StageBulk, "not run in this check"))
		return finishDiagnosis(d)
	}
	bulkURL := opts.BulkURL
	if bulkURL == "" {
		bulkURL = DefaultBulkURL
	}
	bulk := stageBulk(ctx, tun.client, bulkURL, ec)
	finishStage(&bulk)
	d.Stages = append(d.Stages, bulk)
	return finishDiagnosis(d)
}

// downgradeTLSFailure turns a failed tls stage into a warning once the proxy
// stage has passed: the core's own handshake got through, so the failure only
// shows that the test handshake (Go's TLS fingerprint, not the core's uTLS one)
// is filtered, and the node itself is usable.
func downgradeTLSFailure(stages []StageResult) {
	for i := range stages {
		s := &stages[i]
		if s.Stage != StageTLS || s.Status != api.StageStatusFail {
			continue
		}
		s.Status = api.StageStatusWarn
		s.Hint = "The test handshake was cut, but the tunnel's own handshake passed: " +
			"the network filters this TLS fingerprint, not the node. " + s.Hint
		finishStage(s)
	}
}

// finishStage derives OK from Status and drops a hint on a passing stage.
func finishStage(s *StageResult) {
	s.OK = s.Status == api.StageStatusOK || s.Status == api.StageStatusWarn
	if s.Status == api.StageStatusOK {
		s.Hint = ""
	}
	if s.Status != api.StageStatusFail {
		s.Err = ""
	}
}

// finishDiagnosis sets OK, FailedStage and Verdict from the stages.
func finishDiagnosis(d Diagnosis) Diagnosis {
	for i := range d.Stages {
		finishStage(&d.Stages[i])
	}
	d.OK = true
	for _, s := range d.Stages {
		if s.Status == api.StageStatusFail {
			d.OK = false
			d.FailedStage = s.Stage
			break
		}
	}
	d.Verdict = diagnosisVerdict(d)
	return d
}

// stageTitles head the verdict line per stage.
var stageTitles = map[Stage]string{
	StageConfig: "Invalid node configuration",
	StageTCP:    "Server unreachable",
	StageTLS:    "TLS blocked",
	StageProxy:  "Tunnel did not open",
	StageBulk:   "Traffic does not flow",
}

// diagnosisVerdict is the one-line headline: the first failed stage (else
// the first warning) with its hint, or "Node works: N ms, X MB/s".
func diagnosisVerdict(d Diagnosis) string {
	pick := func(status string) *StageResult {
		for i := range d.Stages {
			if d.Stages[i].Status == status {
				return &d.Stages[i]
			}
		}
		return nil
	}
	if s := pick(api.StageStatusFail); s != nil {
		return headline(stageTitles[s.Stage], s)
	}
	if s := pick(api.StageStatusWarn); s != nil {
		return headline("Node works with problems", s)
	}
	var ms, rate int64 = -1, -1
	for _, s := range d.Stages {
		switch s.Stage {
		case StageProxy:
			if s.Status == api.StageStatusOK {
				ms = s.DurationMs
			}
		case StageBulk:
			if s.Status == api.StageStatusOK {
				rate = s.Metrics["bytes_per_sec"]
			}
		}
	}
	switch {
	case ms >= 0 && rate >= 0:
		return fmt.Sprintf("Node works: %d ms, %s", ms, formatRate(rate))
	case ms >= 0:
		return fmt.Sprintf("Node works: %d ms", ms)
	}
	return "Node works"
}

func headline(title string, s *StageResult) string {
	why := s.Hint
	if why == "" {
		why = s.Detail
	}
	if why == "" {
		why = s.Err
	}
	if why == "" {
		return title + " (" + string(s.Stage) + ")"
	}
	return title + " (" + string(s.Stage) + "): " + firstSentence(why)
}

// firstSentence keeps a headline to one line: the text up to the first
// ". " (a hint's cause), or the whole text.
func firstSentence(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.Index(s, ". "); i >= 0 {
		return s[:i+1]
	}
	return s
}

// isReality reports whether the node's stream security is REALITY.
func isReality(p proxy.Profile) bool {
	return p.SecurityLabel() == string(proxy.SecurityReality)
}

// stageConfig validates the node's config by constructing its outbound in
// the core without dialing (ValidateNodeConfig).
func stageConfig(p proxy.Profile, core api.CoreType, ec errorContext) StageResult {
	res := StageResult{Stage: StageConfig}
	start := time.Now()
	err := ValidateNodeConfig(p, core)
	res.DurationMs = time.Since(start).Milliseconds()
	if err != nil {
		res.Status = api.StageStatusFail
		res.Err = err.Error()
		res.Hint = catalogHint(res.Err, ec)
		if res.Hint == "" {
			res.Hint = "The core rejected the node's definition (key size, cipher, missing REALITY keys): re-import the node from its source."
		}
		return res
	}
	res.Status = api.StageStatusOK
	res.Detail = fmt.Sprintf("%s accepts the node's configuration.", coreLabel(core))
	return res
}

func coreLabel(core api.CoreType) string {
	if core == api.CoreXray {
		return "xray"
	}
	return "sing-box"
}

// stageProxy opens the node's ephemeral core and runs the round trip
// through it (warm-up, then a measured request). On success it returns the
// open tunnel for the bulk stage; the caller closes it.
func stageProxy(ctx context.Context, p proxy.Profile, core api.CoreType, stubSuffix, url string, tunExempt bool, resolve nodeResolver, ec errorContext) (StageResult, *probeTunnel) {
	res := StageResult{Stage: StageProxy}
	fail := func(err error) (StageResult, *probeTunnel) {
		res.Status = api.StageStatusFail
		res.Err = err.Error()
		res.Hint = catalogHint(res.Err, ec)
		if res.Hint == "" {
			res.Hint = "The tunnel did not open: the handshake or authentication failed, or the node is misconfigured."
		}
		return res, nil
	}
	tun, err := openProbeTunnel(ctx, p, core, stubSuffix, tunExempt, resolve)
	if err != nil {
		return fail(err)
	}
	d, err := probeThroughClient(ctx, tun.client, url)
	if err != nil {
		tun.Close()
		return fail(err)
	}
	res.DurationMs = d.Milliseconds()
	res.Status = api.StageStatusOK
	res.Detail = fmt.Sprintf("A request through %s returned in %d ms.", coreLabel(core), res.DurationMs)
	return res, tun
}
