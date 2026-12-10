//go:build with_clash_api

// The log-sink half of the §6 instrumentation: sing-box couples the
// PlatformLogWriter hook to the clash-api build tag (see logtap_clash.go), so
// this test runs under the canonical tag set only. The config pins the
// cache-file path (the hook forces the cache-file service) into the test dir.
package engine

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"ironlink/daemon/internal/logs"
)

// TestLogSinkReceivesBoxLines: a session built with a Logger gets the box's
// startup lines at debug although the compiled console level is "panic" —
// the platform writer sees every level — with the platform formatter's
// level/uptime prefix and colors stripped.
func TestLogSinkReceivesBoxLines(t *testing.T) {
	lg, err := logs.New(logs.Options{Level: logs.LevelDebug})
	if err != nil {
		t.Fatal(err)
	}

	sbCfg := []byte(fmt.Sprintf(`{
      "log": {"level":%q},
      "experimental": {"cache_file": {"enabled": true, "path": %q}},
      "inbounds": [{"type":"socks","tag":"socks-in","listen":"127.0.0.1","listen_port":%d}],
      "outbounds": [{"type":"direct","tag":"direct"}],
      "route": {"final":"direct"}
    }`, SingBoxLogLevel, filepath.Join(t.TempDir(), "cache.db"), freePort(t)))
	xrayCfg := []byte(`{
      "log": {"loglevel":"warning"},
      "inbounds": [{"listen":"@il-logsink-stub","protocol":"socks","settings":{"udp":false}}],
      "outbounds": [{"protocol":"freedom","tag":"direct"}]
    }`)

	sess, err := StartWithOptions(sbCfg, xrayCfg, StartOptions{Logger: lg})
	if err != nil {
		t.Fatalf("StartWithOptions: %v", err)
	}
	sess.Close()

	lines := lg.History(1000)
	var boxLines int
	for _, e := range lines {
		if e.Source != logs.SourceSingBox {
			continue
		}
		boxLines++
		if strings.ContainsRune(e.Message, 0x1b) || boxPrefixRE.MatchString(e.Message) {
			t.Errorf("sing-box line kept its console decoration: %q", e.Message)
		}
	}
	if boxLines == 0 {
		t.Fatalf("the logger received no sing-box lines from a debug-gated box: %+v", lines)
	}
}
