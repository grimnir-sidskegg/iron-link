package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ironlink/daemon/internal/api"
	"ironlink/daemon/internal/logs"
)

// teeLogger gives m a memory logger whose lines are also written to w.
func teeLogger(t *testing.T, m *manager, w io.Writer) {
	t.Helper()
	lg, err := logs.New(logs.Options{Level: logs.LevelInfo, Tee: w})
	if err != nil {
		t.Fatal(err)
	}
	m.setLogger(lg)
}

// fileLogger gives m a file-backed logger in a temp dir and returns the dir.
func fileLogger(t *testing.T, m *manager) string {
	t.Helper()
	dir := t.TempDir()
	lg, err := logs.New(logs.Options{Dir: dir, Level: logs.LevelInfo})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lg.Close() })
	m.setLogger(lg)
	return dir
}

// TestLogVerbs: log_history returns the recorded lines oldest first (limit
// honored, default and cap applied, empty omitted), log_files lists the file,
// and log_read returns it, refusing names that are not listed.
func TestLogVerbs(t *testing.T) {
	m := emptyManager(t)
	if resp := m.Handle(api.Request{Command: api.CmdLogHistory}); resp.Status != api.StatusLogHistory || resp.LogLines != nil {
		t.Fatalf("empty history = %+v", resp)
	}
	if resp := m.Handle(api.Request{Command: api.CmdLogFiles}); resp.Status != api.StatusLogFiles || resp.LogFiles != nil {
		t.Fatalf("memory-only log_files = %+v", resp)
	}

	dir := fileLogger(t, m)
	for i := range 5 {
		m.log.Infof("line %d", i)
	}
	m.log.Debugf("filtered")

	limit := 3
	resp := m.Handle(api.Request{Command: api.CmdLogHistory, LogLimit: &limit})
	if resp.Status != api.StatusLogHistory || len(resp.LogLines) != 3 {
		t.Fatalf("log_history(3) = %+v", resp)
	}
	if l := resp.LogLines[0]; l.Message != "line 2" || l.Seq != 3 || l.Level != "info" || l.Source != "daemon" || !strings.HasSuffix(l.Ts, "Z") || len(l.Ts) != 24 {
		t.Fatalf("first line = %+v", l)
	}
	if resp.LogLines[2].Message != "line 4" {
		t.Fatalf("last line = %+v", resp.LogLines[2])
	}
	zero := 0
	if resp := m.Handle(api.Request{Command: api.CmdLogHistory, LogLimit: &zero}); resp.Status != api.StatusError {
		t.Fatalf("log_limit 0 = %+v, want an error", resp)
	}
	huge := 1 << 20
	if resp := m.Handle(api.Request{Command: api.CmdLogHistory, LogLimit: &huge}); len(resp.LogLines) != 5 {
		t.Fatalf("huge limit returned %d lines", len(resp.LogLines))
	}

	files := m.Handle(api.Request{Command: api.CmdLogFiles})
	if files.Status != api.StatusLogFiles || len(files.LogFiles) != 1 {
		t.Fatalf("log_files = %+v", files)
	}
	name := files.LogFiles[0].Name
	onDisk, _ := os.ReadFile(filepath.Join(dir, name))
	if files.LogFiles[0].Size != int64(len(onDisk)) {
		t.Fatalf("listed size %d, file has %d bytes", files.LogFiles[0].Size, len(onDisk))
	}
	chunk := m.Handle(api.Request{Command: api.CmdLogRead, LogFile: &name})
	if chunk.Status != api.StatusLogChunk || chunk.LogChunk == nil || chunk.LogChunk.Data != string(onDisk) || !chunk.LogChunk.EOF ||
		chunk.LogChunk.Offset != 0 || chunk.LogChunk.NextOffset != int64(len(onDisk)) {
		t.Fatalf("log_read = %+v", chunk)
	}
	if strings.Contains(chunk.LogChunk.Data, "filtered") {
		t.Fatal("a line under the gate reached the file")
	}
	off := int64(len(onDisk))
	if resp := m.Handle(api.Request{Command: api.CmdLogRead, LogFile: &name, LogOffset: &off}); resp.Status != api.StatusLogChunk || resp.LogChunk.Data != "" || !resp.LogChunk.EOF {
		t.Fatalf("read at EOF = %+v", resp)
	}
	for _, bad := range []string{"../" + name, filepath.Join(dir, name), "/etc/passwd", "daemon-20200101T000000Z.log", ""} {
		bad := bad
		if resp := m.Handle(api.Request{Command: api.CmdLogRead, LogFile: &bad}); resp.Status != api.StatusError {
			t.Errorf("log_read(%q) = %+v, want an error", bad, resp)
		}
	}
}

// TestSetSettingsLogLevelLive: set_settings moves the gate at once — no
// re-activation flagged for it — and the change itself is logged by key.
func TestSetSettingsLogLevelLive(t *testing.T) {
	m := emptyManager(t)
	var tee bytes.Buffer
	teeLogger(t, m, &tee)
	events := subscribeEvents(t, m)

	doc := m.Handle(api.Request{Command: api.CmdGetSettings}).Settings
	doc.LogLevel = "error"
	resp := m.Handle(api.Request{Command: api.CmdSetSettings, Settings: doc})
	if resp.Status != api.StatusSettings || resp.NeedsReactivation {
		t.Fatalf("set_settings = %+v", resp)
	}
	if !strings.Contains(tee.String(), `settings changed: log_level "info" -> "error"`) {
		t.Fatalf("settings change line missing:\n%s", tee.String())
	}
	m.log.Infof("info after the change")
	m.log.Warnf("warn after the change")
	m.log.Errorf("error after the change")
	if strings.Contains(tee.String(), "after the change") && !strings.Contains(tee.String(), "error after the change") ||
		strings.Contains(tee.String(), "info after the change") || strings.Contains(tee.String(), "warn after the change") {
		t.Fatalf("the error gate let a lower line through:\n%s", tee.String())
	}
	got := collectEvents(events, api.EventLog, 300*time.Millisecond)
	var msgs []string
	for _, e := range got {
		if e.Seq == 0 || e.Ts == "" || e.Source != "daemon" {
			t.Errorf("log event without seq/ts/source: %+v", e)
		}
		msgs = append(msgs, e.Level+" "+e.Message)
	}
	if want := "error error after the change"; msgs[len(msgs)-1] != want {
		t.Fatalf("log events = %v, want the last to be %q", msgs, want)
	}

	// Back to debug: the gate opens live too.
	doc.LogLevel = "debug"
	m.Handle(api.Request{Command: api.CmdSetSettings, Settings: doc})
	m.log.Debugf("debug now visible")
	if !strings.Contains(tee.String(), "debug now visible") {
		t.Fatal("the debug gate did not apply live")
	}
}

// TestEngineRelevantIgnoresLogLevel: a log level change alone never asks for
// a re-activation.
func TestEngineRelevantIgnoresLogLevel(t *testing.T) {
	a := api.Settings{LogLevel: "info", SocksPort: 1}
	b := a
	b.LogLevel = "debug"
	if engineRelevantChanged(a, b) {
		t.Fatal("log_level is applied live; it must not need a re-activation")
	}
	b.SocksPort = 2
	if !engineRelevantChanged(a, b) {
		t.Fatal("socks_port still needs a re-activation")
	}
}

// TestSettingsChangeAlwaysRecorded: the settings-change line is forced past
// the gate — error -> warn, and a non-level change made while the gate sits
// at error, are both recorded.
func TestSettingsChangeAlwaysRecorded(t *testing.T) {
	m := emptyManager(t)
	var tee bytes.Buffer
	teeLogger(t, m, &tee)
	doc := m.Handle(api.Request{Command: api.CmdGetSettings}).Settings
	doc.LogLevel = "error"
	m.Handle(api.Request{Command: api.CmdSetSettings, Settings: doc})
	doc.LogLevel = "warn"
	m.Handle(api.Request{Command: api.CmdSetSettings, Settings: doc})
	doc.LogLevel = "error"
	m.Handle(api.Request{Command: api.CmdSetSettings, Settings: doc})
	doc.SocksPort = 1081
	m.Handle(api.Request{Command: api.CmdSetSettings, Settings: doc})
	for _, want := range []string{
		`settings changed: log_level "info" -> "error"`,
		`settings changed: log_level "error" -> "warn"`,
		`settings changed: log_level "warn" -> "error"`,
		`settings changed: socks_port 10808 -> 1081`,
	} {
		if !strings.Contains(tee.String(), want) {
			t.Errorf("missing %q in:\n%s", want, tee.String())
		}
	}
	if m.log.Level() != logs.LevelError {
		t.Fatalf("gate = %v, want error", m.log.Level())
	}
}

// TestLegacyLastErrorRedactedOnRead: a last_error stored before redaction
// existed (the raw *url.Error text with the token) is redacted when
// list_subscriptions serves it — a disabled subscription never refreshes, so
// it would otherwise keep leaking.
func TestLegacyLastErrorRedactedOnRead(t *testing.T) {
	sub := testSubscription("old", "http://127.0.0.1:9/sub/SECRET-TOKEN-123?token=abc", time.Now().UTC(), 3600, false)
	sub.LastError = `Get "http://127.0.0.1:9/sub/SECRET-TOKEN-123?token=abc": dial tcp 127.0.0.1:9: connect: connection refused`
	m := subLoopManager(t, sub)
	list := m.Handle(api.Request{Command: api.CmdListSubs})
	if len(list.Subscriptions) != 1 {
		t.Fatalf("list = %+v", list)
	}
	got := list.Subscriptions[0].LastError
	if want := `Get "http://127.0.0.1:9/…": dial tcp 127.0.0.1:9: connect: connection refused`; got != want {
		t.Fatalf("last_error = %q, want %q", got, want)
	}
}

// TestSessionLinesNameCores: activate, a live switch and stop each record
// the profile, node, mode and core(s).
func TestSessionLinesNameCores(t *testing.T) {
	m := fixtureManager(t)
	var tee bytes.Buffer
	teeLogger(t, m, &tee)
	if resp := m.Handle(api.Request{Command: api.CmdActivate}); resp.Status != api.StatusActivated {
		t.Fatalf("activate: %+v", resp)
	}
	nodeB := "node-b"
	if sw := m.Handle(api.Request{Command: api.CmdSwitchNode, Node: &nodeB}); sw.Status != api.StatusSwitched {
		t.Fatalf("switch: %+v", sw)
	}
	if st := m.Handle(api.Request{Command: api.CmdStop}); st.Status != api.StatusStopped {
		t.Fatalf("stop: %+v", st)
	}
	for _, want := range []string{
		`activate: profile "main" node "node-a" mode socks core xray (session #1)`,
		`switch: profile "main" node "node-a" -> "node-b" mode socks core sing-box (live, session #1)`,
		`stop: profile "main" node "node-b" mode socks core sing-box (session #1)`,
	} {
		if !strings.Contains(tee.String(), want) {
			t.Errorf("missing %q in:\n%s", want, tee.String())
		}
	}
}
