package engine

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"ironlink/daemon/internal/api"
	ilproxy "ironlink/daemon/internal/proxy"
)

// TestRealNodeDiagnose runs the whole diagnosis ladder against a real node
// and logs every stage — the end-to-end check the unit fakes cannot give.
// Env-gated like the other real-node tests; IRON_LINK_TEST_CORE forces the
// core, IRON_LINK_TEST_CONTROL_SNIS (comma-separated) adds tls controls and
// IRON_LINK_TEST_BULK_URL overrides the bulk download. A node domain
// resolves through the default DNS settings. No live TUN is assumed, so the
// tunnel is unmarked.
//
//	IRON_LINK_TEST_NODE_URL='vless://…' go test -tags '…' -run RealNodeDiagnose -v ./internal/engine/
func TestRealNodeDiagnose(t *testing.T) {
	p := realNodeFromEnv(t)
	var override *api.CoreType
	if c := os.Getenv("IRON_LINK_TEST_CORE"); c != "" {
		ct := api.CoreType(c)
		override = &ct
	}
	core, err := ilproxy.SelectCore(p, api.CoreSingBox, override)
	if err != nil {
		t.Fatalf("select core: %v", err)
	}
	SetNodeDNSSource(func() (Tunables, error) { return DefaultTunables(), nil })
	t.Cleanup(func() { SetNodeDNSSource(nil) })

	opts := DiagnoseOptions{StubSuffix: "realnode-diag", BulkURL: os.Getenv("IRON_LINK_TEST_BULK_URL")}
	if s := os.Getenv("IRON_LINK_TEST_CONTROL_SNIS"); s != "" {
		opts.ControlSNIs = strings.Split(s, ",")
	}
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
