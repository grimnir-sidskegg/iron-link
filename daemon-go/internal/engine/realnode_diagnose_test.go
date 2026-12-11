package engine

import (
	"context"
	"testing"
	"time"

	"ironlink/daemon/internal/api"
	ilproxy "ironlink/daemon/internal/proxy"
)

// TestRealNodeDiagnose runs the whole diagnosis ladder against a real node,
// once per eligible core, and logs every stage — the end-to-end check the
// unit fakes cannot give. Env-gated like the other real-node tests;
// -diag.control-sni (comma-separated) adds tls controls and -diag.bulk-url
// overrides the bulk download. A node domain resolves through the default
// DNS settings. No live TUN is assumed, so the tunnel is unmarked.
//
//	IRON_LINK_TEST_NODE_URL='vless://…' go test -tags '…' -run RealNodeDiagnose -v ./internal/engine/ \
//	  -args -diag.control-sni=a.example.com,b.example.com
func TestRealNodeDiagnose(t *testing.T) {
	forEachRealNodeCore(t, diagnoseRealNode)
}

func diagnoseRealNode(t *testing.T, p ilproxy.Profile, core api.CoreType) {
	SetNodeDNSSource(func() (Tunables, error) { return DefaultTunables(), nil })
	t.Cleanup(func() { SetNodeDNSSource(nil) })
	opts := DiagnoseOptions{StubSuffix: "realnode-diag", BulkURL: *diagBulkURL, ControlSNIs: diagControlSNIs()}
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout+30*time.Second)
	defer cancel()
	d := DiagnoseNode(ctx, p, core, opts)

	t.Logf("core %s ok=%v failed_stage=%q verdict: %s", d.Core, d.OK, d.FailedStage, d.Verdict)
	for _, s := range d.Stages {
		t.Logf("  %-6s %-7s %5d ms  %s", s.Stage, s.Status, s.DurationMs, s.Detail)
		if s.Err != "" {
			t.Logf("         error: %s", s.Err)
		}
		if s.Hint != "" {
			t.Logf("         hint: %s", s.Hint)
		}
		for _, a := range s.Attempts {
			t.Logf("         - %s [%s] %s %d ms %s %s %s", a.Target, a.Family, a.Status, a.DurationMs, a.ErrKind, a.Err, a.Note)
		}
		if len(s.Metrics) > 0 {
			t.Logf("         metrics: %v", s.Metrics)
		}
	}
	if len(d.Stages) != 5 || d.Verdict == "" {
		t.Fatalf("malformed ladder: %+v", d)
	}
	if !d.OK {
		t.Errorf("the node failed the diagnosis at %s: %s", d.FailedStage, d.Verdict)
	}
}
