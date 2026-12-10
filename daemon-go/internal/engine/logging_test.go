package engine

import (
	"strings"
	"testing"

	boxlog "github.com/sagernet/sing-box/log"
	xlog "github.com/xtls/xray-core/common/log"

	"ironlink/daemon/internal/api"
	"ironlink/daemon/internal/logs"
	ilproxy "ironlink/daemon/internal/proxy"
)

func newTestLogger(t *testing.T, lvl logs.Level) *logs.Logger {
	t.Helper()
	lg, err := logs.New(logs.Options{Level: lvl})
	if err != nil {
		t.Fatal(err)
	}
	return lg
}

// TestSingBoxSinkMapping: sing-box levels map onto the daemon's, the gate
// filters before anything is recorded, the platform formatter's colored
// "LEVEL[NNNN] " prefix is stripped (the [connId age] bracket kept), and the
// find_process per-connection lines are dropped.
func TestSingBoxSinkMapping(t *testing.T) {
	lg := newTestLogger(t, logs.LevelDebug)
	w := sinkWriter{lg: lg}
	w.WriteMessage(boxlog.LevelTrace, "TRACE[0001] trace line")
	w.WriteMessage(boxlog.LevelDebug, "DEBUG[0001] debug line")
	w.WriteMessage(boxlog.LevelInfo, "\x1b[36mINFO\x1b[0m[0012] [\x1b[38;5;99m3712\x1b[0m 1.2s] outbound/vless[node-a]: connected")
	w.WriteMessage(boxlog.LevelWarn, "WARN[0012] warn line")
	w.WriteMessage(boxlog.LevelError, "ERROR[0012] error line")
	w.WriteMessage(boxlog.LevelFatal, "FATAL[0012] fatal line")
	w.WriteMessage(boxlog.LevelInfo, "INFO[0000] [123 1s] found process path: /usr/bin/firefox, user: alice")
	w.WriteMessage(boxlog.LevelInfo, "INFO[0000] [124 1s] failed to search process: not found")

	type line struct{ lvl, msg string }
	var got []line
	for _, e := range lg.History(100) {
		if e.Source != logs.SourceSingBox {
			t.Errorf("source = %q, want sing-box", e.Source)
		}
		got = append(got, line{e.Level.String(), e.Message})
	}
	want := []line{
		{"debug", "trace line"},
		{"debug", "debug line"},
		{"info", "[3712 1.2s] outbound/vless[node-a]: connected"},
		{"warn", "warn line"},
		{"error", "error line"},
		{"error", "fatal line"},
	}
	if len(got) != len(want) {
		t.Fatalf("recorded %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("line %d = %+v, want %+v", i, got[i], want[i])
		}
	}

	// The gate: at warn, info/debug lines are not recorded at all.
	lg.SetLevel(logs.LevelWarn)
	before := len(lg.History(100))
	w.WriteMessage(boxlog.LevelInfo, "INFO[0013] filtered")
	w.WriteMessage(boxlog.LevelDebug, "DEBUG[0013] filtered")
	w.WriteMessage(boxlog.LevelWarn, "WARN[0013] kept")
	after := lg.History(100)
	if len(after) != before+1 || after[len(after)-1].Message != "kept" {
		t.Errorf("gate at warn recorded %+v", after[before:])
	}
}

// TestXrayHandlerMapping: xray severities map onto the daemon's levels, access
// and DNS records go to debug, and the gate filters.
func TestXrayHandlerMapping(t *testing.T) {
	lg := newTestLogger(t, logs.LevelDebug)
	SetLogger(lg)
	t.Cleanup(func() { SetLogger(nil) })

	xlog.Record(&xlog.GeneralMessage{Severity: xlog.Severity_Error, Content: "e1"})
	xlog.Record(&xlog.GeneralMessage{Severity: xlog.Severity_Warning, Content: "w1"})
	xlog.Record(&xlog.GeneralMessage{Severity: xlog.Severity_Info, Content: "i1"})
	xlog.Record(&xlog.GeneralMessage{Severity: xlog.Severity_Debug, Content: "d1"})
	xlog.Record(&xlog.AccessMessage{From: "127.0.0.1:5000", To: "tcp:example.com:443", Status: xlog.AccessAccepted})
	lg.SetLevel(logs.LevelWarn)
	xlog.Record(&xlog.GeneralMessage{Severity: xlog.Severity_Info, Content: "filtered"})

	var got []string
	for _, e := range lg.History(100) {
		if e.Source != logs.SourceXray {
			t.Errorf("source = %q, want xray", e.Source)
		}
		got = append(got, e.Level.String()+" "+e.Message)
	}
	want := []string{"error e1", "warn w1", "info i1", "debug d1", "debug from 127.0.0.1:5000 accepted tcp:example.com:443"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("recorded:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// TestXrayHandlerSurvivesEphemeralInstances is the regression: xray's log
// handler is process-global and every core.New registers its own instance's
// handler (whose Close then silences it). After building and closing an
// ephemeral instance — and after ValidateNodeConfig, which constructs one
// without starting it — xray lines must still reach the daemon logger.
func TestXrayHandlerSurvivesEphemeralInstances(t *testing.T) {
	lg := newTestLogger(t, logs.LevelDebug)
	SetLogger(lg)
	t.Cleanup(func() { SetLogger(nil) })

	probe := func(tag string) {
		t.Helper()
		xlog.Record(&xlog.GeneralMessage{Severity: xlog.Severity_Warning, Content: tag})
		for _, e := range lg.History(1000) {
			if e.Source == logs.SourceXray && e.Message == tag {
				return
			}
		}
		t.Fatalf("xray line %q did not reach the daemon logger", tag)
	}
	probe("before")

	// A main-session-like instance, then an ephemeral one built and closed
	// while it runs (a latency probe).
	main, err := BuildXray([]byte(`{
      "log": {"loglevel":"warning"},
      "inbounds": [{"listen":"@il-logtest-main","protocol":"socks","settings":{"udp":false}}],
      "outbounds": [{"protocol":"freedom","tag":"direct"}]
    }`))
	if err != nil {
		t.Fatal(err)
	}
	defer main.Close()
	probe("after main build")

	eph, err := BuildXray([]byte(`{
      "log": {"loglevel":"warning"},
      "inbounds": [{"listen":"@il-logtest-eph","protocol":"socks","settings":{"udp":false}}],
      "outbounds": [{"protocol":"freedom","tag":"direct"}]
    }`))
	if err != nil {
		t.Fatal(err)
	}
	if err := eph.Close(); err != nil {
		t.Fatal(err)
	}
	probe("after ephemeral close")

	p, err := ilproxy.ParseURL("vless://88f2c0dc-a8e3-49f4-89b9-b3b54f1cad3a@203.0.113.1:443?security=reality&sni=example.com&fp=chrome&pbk=MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY&sid=01ab&type=xhttp&mode=auto#node")
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateNodeConfig(p, api.CoreXray); err != nil {
		t.Fatalf("ValidateNodeConfig: %v", err)
	}
	probe("after validate")
}
