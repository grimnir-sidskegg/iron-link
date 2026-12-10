// The log verbs and the manager's side of the daemon's one log stream
// (internal/logs): every recorded line is broadcast as a log event; the GUI
// fetches the backlog with log_history and downloads the files with
// log_files + log_read.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"ironlink/daemon/internal/api"
	"ironlink/daemon/internal/engine"
	"ironlink/daemon/internal/logs"
)

// setLogger installs lg as the manager's logger and wires its live sink to the
// event hub.
func (m *manager) setLogger(lg *logs.Logger) {
	m.log = lg
	lg.SetSink(m.broadcastLog)
}

// newMemoryLogger is the logger a manager starts with (tests, and run() until
// it installs the file-backed one): history + live events only.
func newMemoryLogger() *logs.Logger {
	lg, _ := logs.New(logs.Options{Level: logs.LevelInfo})
	return lg
}

// broadcastLog is the logger's live sink: one log event per recorded line.
// It runs under the logger's lock and must not log; Broadcast never blocks.
func (m *manager) broadcastLog(e logs.Entry) {
	if hub := m.hub; hub != nil {
		hub.Broadcast(api.Event{
			Event: api.EventLog, Seq: e.Seq, Ts: logTimestamp(e.Time),
			Level: e.Level.String(), Source: e.Source, Message: e.Message,
		})
	}
}

// logSink records a daemon line at a level given by name ("error" / "warn" /
// "info" / "debug").
func (m *manager) logSink(level, message string) {
	lvl, err := logs.ParseLevel(level)
	if err != nil {
		lvl = logs.LevelInfo
	}
	m.log.Log(lvl, logs.SourceDaemon, message)
}

func logTimestamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

// logHistory returns the most recent recorded lines, oldest first.
func (m *manager) logHistory(req api.Request) api.Response {
	limit := api.LogHistoryDefault
	if req.LogLimit != nil {
		limit = *req.LogLimit
	}
	if limit <= 0 {
		return errResp("log_limit must be positive")
	}
	limit = min(limit, api.LogHistoryMax)
	entries := m.log.History(limit)
	resp := api.Response{Status: api.StatusLogHistory}
	if len(entries) > 0 {
		resp.LogLines = make([]api.LogLine, len(entries))
		for i, e := range entries {
			resp.LogLines[i] = api.LogLine{
				Seq: e.Seq, Ts: logTimestamp(e.Time), Level: e.Level.String(),
				Source: e.Source, Message: e.Message,
			}
		}
	}
	return resp
}

// logFiles lists the daemon's log files, oldest first (none for a
// memory-only logger).
func (m *manager) logFiles() api.Response {
	files, err := m.log.Files()
	if err != nil {
		return errResp("list log files: " + err.Error())
	}
	resp := api.Response{Status: api.StatusLogFiles}
	for _, f := range files {
		resp.LogFiles = append(resp.LogFiles, api.LogFile{Name: f.Name, Size: f.Size})
	}
	return resp
}

// logRead returns one chunk of one log file. The name must be one log_files
// lists (no paths); a file rotated away meanwhile is an error, the client
// restarts from the list.
func (m *manager) logRead(req api.Request) api.Response {
	if req.LogFile == nil || *req.LogFile == "" {
		return errResp("log_read requires log_file")
	}
	var offset int64
	if req.LogOffset != nil {
		offset = *req.LogOffset
	}
	c, err := m.log.ReadChunk(*req.LogFile, offset)
	if err != nil {
		if errors.Is(err, logs.ErrUnknownFile) {
			return errResp(fmt.Sprintf("no such log file: %q (it may have been rotated away; list the files again)", *req.LogFile))
		}
		return errResp("log_read: " + err.Error())
	}
	return api.Response{Status: api.StatusLogChunk, LogChunk: &api.LogChunk{
		Name: c.Name, Offset: c.Offset, NextOffset: c.NextOffset, EOF: c.EOF, Data: c.Data,
	}}
}

// settingsChangeSummary names the settings that differ, top-level key by key
// (nested documents by key name only; a short scalar with its old -> new
// value). Nothing in the document is secret; the values just stay short.
func settingsChangeSummary(old, cur api.Settings) string {
	a, b := settingsMap(old), settingsMap(cur)
	var keys []string
	for k := range b {
		keys = append(keys, k)
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	var parts []string
	for _, k := range keys {
		ov, nv := a[k], b[k]
		if string(ov) == string(nv) {
			continue
		}
		if isShortScalar(ov) && isShortScalar(nv) {
			parts = append(parts, fmt.Sprintf("%s %s -> %s", k, ov, nv))
		} else {
			parts = append(parts, k)
		}
	}
	return strings.Join(parts, ", ")
}

func settingsMap(s api.Settings) map[string]json.RawMessage {
	raw, _ := json.Marshal(s)
	var m map[string]json.RawMessage
	_ = json.Unmarshal(raw, &m)
	return m
}

func isShortScalar(v json.RawMessage) bool {
	if len(v) == 0 || len(v) > 48 {
		return false
	}
	return v[0] != '{' && v[0] != '['
}

// modeName is the activation mode for log lines.
func modeName(tun bool) string {
	if tun {
		return "tun"
	}
	return "socks"
}

func derefOr(s *string, def string) string {
	if s == nil {
		return def
	}
	return *s
}

// describeActive renders an activation context for log lines.
func describeActive(a *api.PersistedEntry) string {
	if a == nil {
		return "(none)"
	}
	return fmt.Sprintf("profile %q node %q mode %s", derefOr(a.Profile, ""), derefOr(a.Node, ""), modeName(a.Tun))
}

// activationCores names the core(s) carrying the activated node: sing-box
// dispatches every session; an xray-routed node rides the embedded xray; a
// group spans whatever its members use.
func activationCores(p engine.SessionPlan, activeID string) string {
	isXray := func(id string) bool {
		return slices.ContainsFunc(p.XrayNodes, func(n engine.NamedNode) bool { return n.ID == id })
	}
	for _, g := range p.Groups {
		if g.ID != activeID {
			continue
		}
		var nx int
		for _, id := range g.Members {
			if isXray(id) {
				nx++
			}
		}
		switch {
		case nx == 0:
			return fmt.Sprintf("sing-box (group of %d)", len(g.Members))
		case nx == len(g.Members):
			return fmt.Sprintf("xray (group of %d)", len(g.Members))
		}
		return fmt.Sprintf("sing-box+xray (group of %d, %d via xray)", len(g.Members), nx)
	}
	if isXray(activeID) {
		return "xray"
	}
	return "sing-box"
}

// activeGroupLocked is the active selection's group name when it is a group
// (an Auto node whose urltest picks the live member). Callers hold mu.
func (m *manager) activeGroupLocked() (string, bool) {
	if m.active == nil || m.active.NodeID == nil {
		return "", false
	}
	for _, g := range m.plan.Groups {
		if g.ID == *m.active.NodeID {
			return g.Name, true
		}
	}
	return "", false
}

// logDoctorRun records a one-line summary of a doctor-family run — the
// count per status and the names of the checks that did not pass — and
// passes the reply through.
func (m *manager) logDoctorRun(what string, resp api.Response) api.Response {
	if resp.Status != api.StatusDoctorReport {
		m.log.Warnf("%s: %s", what, resp.Message)
		return resp
	}
	counts := map[string]int{}
	var failing []string
	for _, c := range resp.Checks {
		counts[c.Status]++
		if c.Status != "ok" {
			failing = append(failing, fmt.Sprintf("%s (%s)", c.Title, c.Status))
		}
	}
	line := fmt.Sprintf("%s: %d checks, %d ok, %d warn, %d fail", what, len(resp.Checks), counts["ok"], counts["warn"], counts["fail"])
	if len(failing) > 0 {
		line += "; not ok: " + strings.Join(failing, ", ")
	}
	m.log.Infof("%s", line)
	return resp
}

// activeCoresLocked is activationCores for the running session's current
// selection. Callers hold mu.
func (m *manager) activeCoresLocked() string {
	if m.active == nil || m.active.NodeID == nil {
		return "sing-box"
	}
	return activationCores(m.plan, *m.active.NodeID)
}
