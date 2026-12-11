// The node diagnosis ladder (engine.DiagnoseNode) as the daemon serves it:
// the `diagnose` verb, and the `diagnosis` the doctor report carries.
package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"ironlink/daemon/internal/api"
	"ironlink/daemon/internal/engine"
	"ironlink/daemon/internal/proxy"
	"ironlink/daemon/internal/store"
)

// diagnoseSlack extends the diagnosis deadline beyond the proxy-stage budget
// for the stages around it: tcp (every address, then the repeated
// connects), tls and the bounded bulk download.
const diagnoseSlack = 30 * time.Second

// errNoNodeToDiagnose: no node was named and there is no active node.
var errNoNodeToDiagnose = errors.New("no node named and the profile has no active node")

// diagnose runs the staged diagnosis (G5) for ONE node — the named node, or
// the resolved profile's active node when none is named. Heavier than
// test_latency, so it is single-node by design.
func (m *manager) diagnose(req api.Request) api.Response {
	info, err := m.diagnoseNodeRef(req.Node)
	if err != nil {
		return errResp(err.Error())
	}
	return api.Response{Status: api.StatusDiagnosis, Diagnosis: info}
}

// diagnoseNodeRef resolves the node (ref = id or name; nil/"" = the active
// node of the running session's profile, else of the stored active profile)
// and runs the ladder with the stored settings.
func (m *manager) diagnoseNodeRef(ref *string) (*api.DiagnosisInfo, error) {
	m.mu.Lock()
	profileName := ""
	tunActive := false
	if m.active != nil && m.active.Profile != nil {
		profileName = *m.active.Profile
		tunActive = m.active.Tun // a live auto_redirect TUN → exempt the sing-box tunnel's dials
	}
	m.mu.Unlock()
	if profileName == "" {
		name, err := m.store.ActiveProfileName()
		if err != nil {
			return nil, err
		}
		if name == "" {
			return nil, errors.New("no active profile to diagnose")
		}
		profileName = name
	}
	prof, err := m.store.LoadProfile(profileName)
	if err != nil {
		return nil, err
	}

	var node *store.Node
	if ref != nil && *ref != "" {
		if node = prof.FindNode(*ref); node == nil {
			return nil, fmt.Errorf("node %q not found in profile %q", *ref, profileName)
		}
	} else if node = prof.ActiveNode(); node == nil {
		return nil, errNoNodeToDiagnose
	}
	if node.IsGroup() {
		return nil, errors.New("cannot diagnose a group; diagnose one of its members instead")
	}
	return m.runDiagnosis(node, tunActive)
}

// runDiagnosis runs the ladder for one dialable node.
func (m *manager) runDiagnosis(node *store.Node, tunActive bool) (*api.DiagnosisInfo, error) {
	core, err := proxy.SelectCore(node.Profile(), api.CoreSingBox, node.Preferences.CoreOverride)
	if err != nil {
		return nil, err
	}
	probeURL, probeBudget := m.probeParams()
	opts := engine.DiagnoseOptions{StubSuffix: node.ID, URL: probeURL, TunExempt: tunActive}
	if s, err := m.store.LoadSettings(); err == nil {
		opts.Families = engine.NodeFamilyPolicy(s.IPVersion, s.DNS.Strategy)
		if s.Diagnostics != nil {
			opts.ControlSNIs = s.Diagnostics.ControlSNIs
			opts.BulkURL = s.Diagnostics.BulkURL
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), probeBudget+diagnoseSlack)
	defer cancel()
	d := engine.DiagnoseNode(ctx, node.Profile(), core, opts)
	return diagnosisInfo(node.DisplayName(), d), nil
}

// diagnosisInfo maps the engine's ladder to the wire shape.
func diagnosisInfo(name string, d engine.Diagnosis) *api.DiagnosisInfo {
	info := &api.DiagnosisInfo{
		Node: name, OK: d.OK, FailedStage: string(d.FailedStage),
		Verdict: d.Verdict, Core: string(d.Core),
		Stages: []api.StageInfo{},
	}
	for _, s := range d.Stages {
		si := api.StageInfo{
			Stage: string(s.Stage), OK: s.OK, Status: s.Status, DurationMs: s.DurationMs,
			Error: s.Err, Detail: s.Detail, Hint: s.Hint, Metrics: s.Metrics,
		}
		for _, a := range s.Attempts {
			si.Attempts = append(si.Attempts, api.StageAttempt{
				Target: a.Target, Family: a.Family, Status: a.Status, DurationMs: a.DurationMs,
				Error: a.Err, ErrorKind: a.ErrKind, Note: a.Note,
			})
		}
		info.Stages = append(info.Stages, si)
	}
	return info
}
