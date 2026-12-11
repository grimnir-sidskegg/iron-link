package main

import (
	"strings"
	"testing"
	"time"

	"ironlink/daemon/internal/api"
	"ironlink/daemon/internal/engine"
)

func TestClockCheck(t *testing.T) {
	cases := []struct {
		r      engine.ClockReport
		status string
		want   string
	}{
		{engine.ClockReport{Host: "ref.example.com", Offset: 2 * time.Second}, "ok", "correct"},
		{engine.ClockReport{Host: "ref.example.com", Offset: -45 * time.Second}, "warn", "45s behind"},
		{engine.ClockReport{Host: "ref.example.com", Offset: 10 * time.Minute}, "fail", "10m0s ahead of"},
		{engine.ClockReport{Err: "ref.example.com: i/o timeout"}, "warn", "Could not check"},
	}
	for _, c := range cases {
		got := clockCheck(c.r)
		if got.ID != "clock" || got.Status != c.status || !strings.Contains(got.Summary, c.want) {
			t.Errorf("%+v: got %s %q", c.r, got.Status, got.Summary)
		}
		if c.r.Err == "" && !strings.Contains(strings.Join(got.Details, "\n"), "ref.example.com") {
			t.Errorf("details must name the reference host: %v", got.Details)
		}
	}
}

// TestDiagnosisInfoMapsEveryField: the wire shape carries the engine's
// stages one to one.
func TestDiagnosisInfoMapsEveryField(t *testing.T) {
	info := diagnosisInfo("tokyo", engine.Diagnosis{
		OK: false, FailedStage: engine.StageTCP, Verdict: "Server unreachable (tcp): No answer.", Core: api.CoreXray,
		Stages: []engine.StageResult{{
			Stage: engine.StageTCP, Status: "fail", Err: "boom", Detail: "d", Hint: "h", DurationMs: 0,
			Attempts: []engine.Attempt{{Target: "198.51.100.7:443", Family: "ipv4", Status: "fail", DurationMs: 5000, Err: "i/o timeout", ErrKind: "timeout"}},
			Metrics:  map[string]int64{"tries": 1},
		}},
	})
	s := info.Stages[0]
	if info.Core != "Xray" || info.Verdict == "" || info.FailedStage != "tcp" || s.Status != "fail" || s.Hint != "h" ||
		len(s.Attempts) != 1 || s.Attempts[0].ErrorKind != "timeout" || s.Attempts[0].Family != "ipv4" || s.Metrics["tries"] != 1 {
		t.Fatalf("%+v", info)
	}
}

// TestDoctorUnknownNodeErrors: a doctor request naming a node that is not
// in the profile is an error (before any probe runs).
func TestDoctorUnknownNodeErrors(t *testing.T) {
	m := emptyManager(t)
	if got := m.Handle(api.Request{Command: api.CmdCreateProfile, Profile: strPtr("main")}); got.Status != api.StatusOk {
		t.Fatalf("create_profile: %+v", got)
	}
	if got := m.Handle(api.Request{Command: api.CmdSetActiveProfile, Profile: strPtr("main")}); got.Status != api.StatusOk {
		t.Fatalf("set_active_profile: %+v", got)
	}
	got := m.Handle(api.Request{Command: api.CmdDoctor, Node: strPtr("ghost")})
	if got.Status != api.StatusError || !strings.Contains(got.Message, "ghost") {
		t.Fatalf("doctor with an unknown node: %+v", got)
	}
}
