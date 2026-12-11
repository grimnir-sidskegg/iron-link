package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"time"

	"ironlink/daemon/internal/api"
	"ironlink/daemon/internal/engine"
	"ironlink/daemon/internal/ipc"
	"ironlink/daemon/internal/logs"
	"ironlink/daemon/internal/proxy"
	"ironlink/daemon/internal/routing"
	"ironlink/daemon/internal/store"
	"ironlink/daemon/internal/update"
)

// The SOCKS port and probe budget live in the settings document
// (store.DefaultSettings); the manager fields below are TEST overrides
// only (zero = settings-driven).

// tunInterfaceName returns the fixed TUN device name, or "" on macOS where
// only kernel-assigned utunN names are allowed (sing-box auto-assigns).
func tunInterfaceName() string {
	if runtime.GOOS == "darwin" {
		return ""
	}
	return "tun777"
}

// manager owns the daemon's data-plane state: at most one engine.Session (the
// embedded sing-box + xray pair) plus the Activate context it was started
// from. It is the G2 replacement of the G1 stub handlers.
//
// Activation is capability-driven (proxy.SelectCore per node, honoring the
// per-node core_override): every sing-box-eligible node embeds as a native
// selector member; the active node, when xray-routed (xhttp, or pinned to
// xray), joins the selector as the xray-reality outbound. SwitchNode is LIVE
// (in-process selector) for embedded members and a re-activation otherwise —
// v1 keeps one xray instance per active xray node.
type manager struct {
	store     *store.Store
	hub       *ipc.Hub // set right after construction (hub's snapshot is m.Snapshot)
	socksPort int      // TEST override of settings.socks_port (0 = settings)
	// log is the daemon's one log stream (manager_logs.go): a memory-only
	// logger from newManager, the file-backed one once run() installs it.
	log *logs.Logger
	// version is the daemon's build version (the package-level stamp, at least
	// "dev"), carried on every status reply so clients can confirm what they
	// talk to — e.g. after an update restart.
	version string

	// mu guards the session state. It IS held across engine.Start/Close —
	// activations are deliberately serialized; a second Activate waits, then
	// REPLACES the session (stop-then-start semantics).
	mu        sync.Mutex
	sess      *engine.Session
	plan      engine.SessionPlan // the embedded node set (IsMember = live-switchable)
	startedAt time.Time
	active    *api.PersistedEntry
	// routing is the running session's routing as stored (m.plan.Routing is
	// the compiled copy, unresolvable targets folded onto the selector);
	// routingWarnings names each such fallback, for status and state.
	routing         *routing.Config
	routingWarnings []string
	// stopTraffic ends the running session's per-second Traffic emitter.
	stopTraffic chan struct{}
	// activations counts engine.Start calls — observability for "did that
	// switch re-activate or live-select" (asserted by tests, cheap to keep).
	activations int

	// probeTimeout is the TEST override of settings.latency_probe.budget_secs
	// (0 = settings; the default budget is sized for slow xhttp/xmux cold
	// starts — a too-eager cap mislabels working xhttp nodes unreachable).
	probeTimeout time.Duration

	// updateResult caches the last successful update check (served over the
	// wire by check_update); guarded by mu. The check loop itself never
	// holds mu across network I/O (manager_update.go).
	updateResult *update.Result
	// updateLastAttempt is when the last check attempt started (the loop's
	// daily cadence keys on it, so a forced check also pushes the next
	// automatic one out); updateAnnounced is the last version broadcast as
	// update_available (the daily tick must not re-announce it). Under mu.
	updateLastAttempt time.Time
	updateAnnounced   string
	// The installer download state machine (manager_update.go):
	// updateDownloadState is "" (none) / "downloading" / "downloaded" /
	// "verified" / "failed"; the received/total counters are live only
	// while downloading; updateFilePath is the landed artifact and
	// updateFileArtifact the manifest facts it was downloaded against
	// (apply verifies against THESE — a later check may cache a different
	// artifact, and then the staged file is discarded, never re-described);
	// updateProgressAt rate-limits the update_progress broadcast;
	// updateDownloadCancel / updateDownloadDone let shutdown abort a
	// running transfer and wait for its temp-file cleanup. All under mu —
	// the download I/O itself never holds it.
	updateDownloadState    string
	updateDownloadReceived int64
	updateDownloadTotal    int64
	updateFilePath         string
	updateFileArtifact     *update.Artifact
	updateProgressAt       time.Time
	updateDownloadCancel   context.CancelFunc
	updateDownloadDone     chan struct{}
	// updateURLs replaces the production manifest mirrors (the startup
	// IRON_LINK_UPDATE_URL override, or a test); updateTransport / updateNow
	// / updateDir are TEST overrides (zero = the settings-driven transport
	// chooser / the real clock / update.UpdatesDir).
	updateURLs      []string
	updateTransport http.RoundTripper
	updateNow       func() time.Time
	updateDir       string

	// subRetry is the background subscription refresh's failure backoff
	// (manager_subscriptions.go), keyed by subscription id and kept in
	// memory only; under mu. subInitialDelay / subTickInterval are the
	// TEST overrides of that loop's timings (0 = defaults), set before the
	// loop starts.
	subRetry        map[string]subscriptionRetry
	subInitialDelay time.Duration
	subTickInterval time.Duration
}

func newManager(st *store.Store) *manager {
	m := &manager{store: st, version: version, subRetry: map[string]subscriptionRetry{}}
	m.setLogger(newMemoryLogger())
	// xray node domains resolve through the settings' DNS; with no session
	// running the engine reads them from the store at each lookup.
	engine.SetNodeDNSSource(func() (engine.Tunables, error) {
		s, err := st.LoadSettings()
		if err != nil {
			return engine.Tunables{}, err
		}
		return tunablesFromSettings(s), nil
	})
	return m
}

// probeParams resolves the latency-probe endpoint and budget: settings,
// unless a test injected m.probeTimeout.
func (m *manager) probeParams() (string, time.Duration) {
	url, budget := engine.ProbeURL, 45*time.Second
	if s, err := m.store.LoadSettings(); err == nil {
		url = s.LatencyProbe.URL
		budget = time.Duration(s.LatencyProbe.BudgetSecs) * time.Second
	}
	if m.probeTimeout != 0 {
		budget = m.probeTimeout
	}
	return url, budget
}

// Handle dispatches one control verb (ipc.HandlerFunc).
func (m *manager) Handle(req api.Request) api.Response {
	switch req.Command {
	case api.CmdStatus:
		return m.status()
	case api.CmdActivate:
		return m.activate(req)
	case api.CmdStop:
		return m.stop(req)
	case api.CmdSwitchNode:
		return m.switchNode(req)
	case api.CmdTestLatency:
		return m.testLatency(req)
	case api.CmdDiagnose:
		return m.diagnose(req)
	case api.CmdTrafficApps:
		return m.trafficApps(req)
	case api.CmdTrafficDestinations:
		return m.trafficDestinations(req)
	case api.CmdDoctor:
		return m.logDoctorRun("doctor", m.doctor(req))
	case api.CmdDoctorNodes:
		return m.logDoctorRun("doctor (all nodes)", m.doctorNodes())
	case api.CmdNetworkReport:
		return m.logDoctorRun("network report", m.networkReport())
	case api.CmdForwardingCheck:
		return m.logDoctorRun("forwarding check", m.forwardingReport())

	// The G3 store verbs (manager_store.go).
	case api.CmdListProfiles:
		return m.listProfiles()
	case api.CmdCreateProfile:
		return m.createProfile(req)
	case api.CmdDeleteProfile:
		return m.deleteProfile(req)
	case api.CmdSetActiveProfile:
		return m.setActiveProfile(req)
	case api.CmdListNodes:
		return m.listNodes(req)
	case api.CmdSelectNode:
		return m.selectNode(req)
	case api.CmdAddNode:
		return m.addNode(req)
	case api.CmdRemoveNode:
		return m.removeNode(req)
	case api.CmdSetNodePrefs:
		return m.setNodePrefs(req)
	case api.CmdUpsertGroup:
		return m.upsertGroup(req)
	case api.CmdGetGroup:
		return m.getGroup(req)
	case api.CmdGetNode:
		return m.getNode(req)
	case api.CmdListSubs:
		return m.listSubscriptions(req)
	case api.CmdAddSub:
		return m.addSubscription(req)
	case api.CmdRefreshSubs:
		return m.refreshSubscriptions(req)
	case api.CmdRemoveSub:
		return m.removeSubscription(req)
	case api.CmdUpdateSub:
		return m.updateSubscription(req)
	case api.CmdListRouting:
		return m.listRouting(req)
	case api.CmdSelectRouting:
		return m.selectRouting(req)
	case api.CmdGetRouting:
		return m.getRouting(req)
	case api.CmdUpsertRouting:
		return m.upsertRouting(req)
	case api.CmdRemoveRouting:
		return m.removeRouting(req)
	case api.CmdRoutingSchema:
		// Pure data (no lock): the condition table for THIS daemon's
		// platform and pinned sing-box.
		return api.Response{Status: api.StatusRoutingSchema, RoutingSchema: routing.SchemaFor(runtime.GOOS)}

	// The settings verbs (manager_settings.go).
	case api.CmdGetSettings:
		return m.getSettings()
	case api.CmdSetSettings:
		return m.setSettings(req)

	// The update verbs (manager_update.go).
	case api.CmdCheckUpdate:
		return m.checkUpdate(req)
	case api.CmdDownloadUpdate:
		return m.downloadUpdate()
	case api.CmdApplyUpdate:
		return m.applyUpdate()

	// The log verbs (manager_logs.go).
	case api.CmdLogHistory:
		return m.logHistory(req)
	case api.CmdLogFiles:
		return m.logFiles()
	case api.CmdLogRead:
		return m.logRead(req)

	default:
		return errResp("unimplemented verb: " + req.Command)
	}
}

func errResp(msg string) api.Response {
	return api.Response{Status: api.StatusError, Message: msg}
}

// activate resolves NAMES from the wire to a stored node (the wire never
// carries paths or config — that is the trust boundary), compiles the node
// to native core configs, and starts the Session, REPLACING any running
// one. The resolve/compile half runs with no lock held (prepareActivation);
// the start half takes mu (startActivationLocked).
func (m *manager) activate(req api.Request) api.Response {
	prep, err := m.prepareActivation(req)
	if err != nil {
		m.log.Warnf("activate: %v", err)
		return errResp(err.Error())
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.startActivationLocked(prep)
}

// activation is a prepared activate — names resolved, plan built, both core
// configs compiled — ready to start under mu. It is prepared with no lock
// held so a caller can start it conditionally: the background subscription
// reconnect starts one only while the session it was decided against still
// runs.
type activation struct {
	profileName string
	nodeName    string
	nodeID      string
	routing     *routing.Config // nil = no routing, everything through the selector
	tun         bool
	plan        engine.SessionPlan
	warnings    []string // routing targets that fell back to the selector
	sbCfg       []byte
	xrayCfg     []byte
}

// prepareActivation is the lock-free half of activate: resolve the profile,
// node (id or name) and routing by name, build the plan and compile the core
// configs.
func (m *manager) prepareActivation(req api.Request) (activation, error) {
	var prep activation
	profileName := ""
	if req.Profile != nil {
		profileName = *req.Profile
	}
	if profileName == "" {
		name, err := m.store.ActiveProfileName()
		if err != nil {
			return prep, err
		}
		if name == "" {
			return prep, errors.New("no profile named and no active profile set")
		}
		profileName = name
	}

	prof, err := m.store.LoadProfile(profileName)
	if err != nil {
		return prep, err
	}

	var node *store.Node
	if req.Node != nil && *req.Node != "" {
		if node = prof.FindNode(*req.Node); node == nil {
			return prep, fmt.Errorf("node %q not found in profile %q", *req.Node, profileName)
		}
	} else if node = prof.ActiveNode(); node == nil {
		return prep, fmt.Errorf("profile %q has no active node; name one in the request", profileName)
	}

	// Routing: an explicit name must exist; nil falls back to the profile's
	// active routing (nil = no routing, everything through the selector).
	var routingCfg *routing.Config
	if req.Routing != nil && *req.Routing != "" {
		if routingCfg = prof.FindRouting(*req.Routing); routingCfg == nil {
			return prep, fmt.Errorf("routing %q not found in profile %q", *req.Routing, profileName)
		}
	} else {
		routingCfg = prof.ActiveRouting()
	}

	plan, warnings, err := buildPlanLogged(m.log, prof, node, routingCfg)
	if err != nil {
		return prep, err
	}
	// Rule-set cache + selector persistence live next to the profiles (the
	// platform log writer forces the cache-file service; an explicit path
	// keeps it out of the daemon's cwd).
	plan.CachePath = filepath.Join(m.store.Dir(), "cache.db")

	settings, err := m.store.LoadSettings()
	if err != nil {
		return prep, err
	}
	tunables := tunablesFromSettings(settings)
	plan.Tunables = &tunables
	socksPort := settings.SocksPort
	if m.socksPort != 0 {
		socksPort = m.socksPort
	}

	tun := req.Tun != nil && *req.Tun
	var sbCfg, xrayCfg []byte
	if tun {
		// Fail fast with a clear message if we can't open a TUN (not elevated)
		// instead of surfacing a buried access-denied from sing-box.
		if err := engine.EnsureTUNPrivilege(); err != nil {
			return prep, err
		}
		sbCfg, xrayCfg, err = engine.PlanTUNConfigs(plan, tunInterfaceName())
	} else {
		sbCfg, xrayCfg, err = engine.PlanSocksConfigs(plan, "127.0.0.1", socksPort)
	}
	if err != nil {
		return prep, err
	}
	return activation{
		profileName: profileName,
		nodeName:    node.DisplayName(),
		nodeID:      node.ID,
		routing:     routingCfg,
		tun:         tun,
		plan:        plan,
		warnings:    warnings,
		sbCfg:       sbCfg,
		xrayCfg:     xrayCfg,
	}, nil
}

// startActivationLocked is the locked half of activate: stop the running
// session, if any, start the prepared one and record it as the active
// context. Callers hold mu.
func (m *manager) startActivationLocked(prep activation) api.Response {
	// Replace semantics: a running session is stopped first, so Activate is
	// also "switch profile/node/mode".
	if m.sess != nil {
		m.stopTrafficLocked()
		if err := m.sess.Close(); err != nil {
			m.sess = nil
			m.active, m.routing, m.routingWarnings = nil, nil, nil
			return errResp("stopping the previous session: " + err.Error())
		}
		m.sess = nil
		m.active, m.routing, m.routingWarnings = nil, nil, nil
	}

	sess, err := engine.StartWithOptions(prep.sbCfg, prep.xrayCfg, engine.StartOptions{Logger: m.log})
	if err != nil {
		m.log.Errorf("activate: profile %q node %q failed to start: %v", prep.profileName, prep.nodeName, err)
		m.broadcastStateLocked()
		return errResp("start session: " + err.Error())
	}

	// A selector PERSISTS its live selection to cache.db and RESTORES it ahead
	// of the configured `default` on the next Start (sing-box
	// group.Selector.Start), so a re-activation — or a fresh start with a
	// populated cache — can silently come up live on a STALE cached node
	// instead of the one just activated (a native member left in the cache from
	// an earlier live switch is a member of the new plan, so its restore wins).
	// That makes the very first status readback report the wrong live node,
	// which the client cannot correct. Pin the selector to the activation's node
	// so the live node is ALWAYS the activation intent. A no-op when the cache
	// already agrees (early return, no connection interrupt) and harmless for a
	// selector-less single-node session (the error is ignored).
	_ = sess.SelectOutbound(prep.plan.ActiveTag)

	m.sess = sess
	m.plan = prep.plan
	m.routing, m.routingWarnings = prep.routing, prep.warnings
	for _, w := range prep.warnings {
		m.log.Warnf("%s", w)
	}
	m.activations++
	m.log.Infof("activate: profile %q node %q mode %s core %s (session #%d)",
		prep.profileName, prep.nodeName, modeName(prep.tun), activationCores(prep.plan, prep.nodeID), m.activations)
	m.startedAt = time.Now()
	profileName, nodeName, nodeID := prep.profileName, prep.nodeName, prep.nodeID
	m.active = &api.PersistedEntry{
		Profile: &profileName,
		Node:    &nodeName,
		NodeID:  &nodeID,
		Tun:     prep.tun,
	}
	// Persist the CANONICAL routing name (the request may have passed an id,
	// or nil resolved to the active routing).
	if prep.routing != nil {
		m.active.Routing = &prep.routing.Name
	}
	m.saveLastSessionLocked()
	m.startTrafficEmitterLocked()
	m.broadcastStateLocked()
	return api.Response{Status: api.StatusActivated, Entries: m.entriesLocked()}
}

// startTrafficEmitterLocked spawns the per-second Traffic{up,down} event
// emitter for the session just started (the in-process replacement of
// the Clash /traffic WS). Deltas, not totals; emitted only while someone
// subscribes. Callers hold mu and a non-nil sess.
func (m *manager) startTrafficEmitterLocked() {
	stop := make(chan struct{})
	m.stopTraffic = stop
	sess := m.sess
	// Seed the live-node baseline from the state the activation just broadcast,
	// so the first tick only pushes when the urltest has actually moved.
	lastLive := ""
	if _, id := m.liveNodeLocked(); id != nil {
		lastLive = *id
	}
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		var lastUp, lastDown int64
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				up, down := sess.Traffic()
				deltaUp, deltaDown := uint64(up-lastUp), uint64(down-lastDown)
				lastUp, lastDown = up, down
				if m.hub != nil && m.hub.SubscriberCount() > 0 {
					m.hub.Broadcast(api.Event{Event: api.EventTraffic, Up: &deltaUp, Down: &deltaDown})
				}
				// An urltest auto-switch changes the live node with NO event of
				// its own; detect the move on this same 1 Hz tick and push a
				// State so the client's badge follows without the 5 s poll.
				m.broadcastLiveChange(sess, &lastLive)
			}
		}
	}()
}

// broadcastLiveChange pushes a State event when the session's live node
// moved since lastLive (an urltest auto-switch). It takes mu itself — the
// emitter goroutine holds none — and no-ops for a stale goroutine whose session
// was already torn down, so a late tick never broadcasts the wrong session's
// state. Broadcast is skipped with no subscribers (same as the traffic emit).
func (m *manager) broadcastLiveChange(sess *engine.Session, lastLive *string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sess != sess {
		return // this goroutine's session was replaced; let it drain and exit
	}
	cur := ""
	if _, id := m.liveNodeLocked(); id != nil {
		cur = *id
	}
	if cur == *lastLive {
		return
	}
	*lastLive = cur
	if g, ok := m.activeGroupLocked(); ok && cur != "" {
		name, _ := m.plan.DisplayNameForTag(cur)
		m.log.Infof("auto group %q: live node now %q", g, name)
	}
	if m.hub != nil && m.hub.SubscriberCount() > 0 {
		m.hub.Broadcast(m.stateEventLocked())
	}
}

// stopTrafficLocked ends the emitter of the session being torn down. Callers
// hold mu.
func (m *manager) stopTrafficLocked() {
	if m.stopTraffic != nil {
		close(m.stopTraffic)
		m.stopTraffic = nil
	}
}

// saveLastSessionLocked persists the activation INTENT for restore-on-start.
// Best-effort: a write failure must not fail the activation that already
// succeeded. Callers hold mu and a non-nil active.
func (m *manager) saveLastSessionLocked() {
	if err := m.store.SaveLastSession(*m.active); err != nil {
		m.log.Warnf("persist last session: %v", err)
	}
}

// buildPlan runs capability selection over EVERY node of the profile
// (tunEngine = sing-box, the per-node core_override honored): sing-box-eligible
// nodes embed as native selector members; every xray-eligible node embeds as a
// member of the one xray instance, so switching among them is live. The ACTIVE
// xray node, when any, is XrayNodes[0] (xray's default outbound). A non-active
// node that no core can dial — or that xray cannot actually build an outbound
// for — is skipped with a log, not fatal (one broken node must not brick every
// activation); the ACTIVE node failing either check fails the activation.
// Groups lower to urltests: the active one, plus every group rc targets. A
// routing target the plan cannot resolve falls back to the selector; the
// returned warnings name each one.
func buildPlan(prof *store.Profile, active *store.Node, rc *routing.Config) (engine.SessionPlan, []string, error) {
	return buildPlanLogged(nil, prof, active, rc)
}

// buildPlanLogged is buildPlan with its notes (a skipped node, a group member
// that no longer resolves) recorded on lg; nil drops them.
func buildPlanLogged(lg *logs.Logger, prof *store.Profile, active *store.Node, rc *routing.Config) (engine.SessionPlan, []string, error) {
	plan := engine.SessionPlan{Routing: rc}
	// Selector member tags are the stable node UUIDs (DisplayName may collide),
	// so the active default is addressed by id too.
	plan.ActiveTag = active.ID

	for i := range prof.Nodes {
		n := &prof.Nodes[i]
		if n.IsGroup() {
			// A group is not a dialable member; the groups in play are lowered to
			// urltests below, once every dialable member is known.
			continue
		}
		isActive := n.ID == active.ID
		core, err := proxy.SelectCore(n.Profile(), api.CoreSingBox, n.Preferences.CoreOverride)
		if err != nil {
			if isActive {
				return plan, nil, err
			}
			continue
		}
		named := engine.NamedNode{ID: n.ID, Name: n.DisplayName(), Profile: n.Profile()}
		if core == api.CoreSingBox {
			plan.Natives = append(plan.Natives, named)
			continue
		}
		// xray-routed: confirm xray can actually build the outbound before it
		// joins the instance (a broken non-active member must not fail the
		// whole activation, but a member that reaches compile and fails there
		// would).
		if _, ok, xerr := n.Profile().XrayOutbound(); xerr != nil || !ok {
			if xerr == nil {
				xerr = fmt.Errorf("xray cannot dial %s nodes", n.Profile().Kind())
			}
			if isActive {
				return plan, nil, fmt.Errorf("active node %q: %w", n.DisplayName(), xerr)
			}
			lg.Warnf("plan: skipping xray node %q: %v", n.DisplayName(), xerr)
			continue
		}
		if isActive { // the active xray node is the instance's default (element 0)
			plan.XrayNodes = append([]engine.NamedNode{named}, plan.XrayNodes...)
		} else {
			plan.XrayNodes = append(plan.XrayNodes, named)
		}
	}

	// Lower the active group, then every group the routing targets (a rule
	// pointing at an unlowered group would resolve to nothing), to a urltest
	// over its members that actually embedded as dialable selector members (a
	// churned / undialable member is dropped; the active group with none left
	// fails the activation). plan.Groups stays empty until the end, so IsMember
	// tests only the dialable members.
	var groups []*store.Node
	if active.IsGroup() {
		groups = append(groups, active)
	}
	// The routing targets, as pointers into a copy of rc (the fallback below
	// rewrites them; the stored config stays as the user wrote it).
	var targets []*routing.RuleTarget
	if rc != nil {
		cp := *rc
		cp.Rules = slices.Clone(rc.Rules)
		plan.Routing = &cp
		targets = append(targets, &cp.DefaultTarget)
		for i := range cp.Rules {
			targets = append(targets, &cp.Rules[i].Target)
		}
		for _, t := range targets {
			if t.Kind != routing.TargetNode {
				continue
			}
			if g := prof.FindNodeByID(t.Node); g != nil && g.IsGroup() && !slices.ContainsFunc(groups, func(n *store.Node) bool { return n.ID == g.ID }) {
				groups = append(groups, g)
			}
		}
	}
	lowered := make([]engine.GroupPlan, 0, len(groups))
	for _, g := range groups {
		var members []string
		for _, id := range resolveGroupMemberIDs(lg, prof, g) {
			if plan.IsMember(id) {
				members = append(members, id)
			}
		}
		if len(members) == 0 && g.ID == active.ID {
			return plan, nil, fmt.Errorf("group %q has no dialable members to select among", g.DisplayName())
		}
		if len(members) == 0 {
			continue // a routing target only: falls back below
		}
		lowered = append(lowered, engine.GroupPlan{
			ID:        g.ID,
			Name:      g.DisplayName(),
			Members:   members,
			ProbeURL:  g.Group.Probe.URL,
			Interval:  time.Duration(g.Group.Probe.IntervalSec) * time.Second,
			Tolerance: g.Group.Probe.Tolerance,
		})
	}
	plan.Groups = lowered

	// A target this plan cannot resolve — its node or group gone from the
	// profile (a removed subscription, a provider drop), a group left with no
	// dialable member, an undialable node — falls back to the selector (the
	// active node) with a warning instead of failing every activation.
	var warnings []string
	for i, t := range targets {
		if t.Kind != routing.TargetNode || plan.IsMember(t.Node) {
			continue
		}
		where := "default target"
		if i > 0 {
			where = fmt.Sprintf("rule %d", i)
		}
		reason := "no longer exists in the profile"
		what := "node " + t.Node
		if n := prof.FindNodeByID(t.Node); n != nil && n.IsGroup() {
			what, reason = fmt.Sprintf("group %q (%s)", n.DisplayName(), n.ID), "has no dialable members"
		} else if n != nil {
			what, reason = fmt.Sprintf("node %q (%s)", n.DisplayName(), n.ID), "cannot be dialed"
		}
		warnings = append(warnings, fmt.Sprintf("routing %q %s: %s %s; using the active node instead", rc.Name, where, what, reason))
		*t = routing.RuleTarget{Kind: routing.TargetDefaultProxy}
	}
	return plan, warnings, nil
}

// stop closes the running session. Role-scoped stop died with the pid model:
// the embedded cores live and die as ONE session (closing only xray would
// sever the bridge), so a role argument is rejected rather than half-honored.
func (m *manager) stop(req api.Request) api.Response {
	if req.Role != nil {
		return errResp("role-scoped stop is not supported in the embedded model; stop the whole session")
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sess == nil {
		return api.Response{Status: api.StatusIdle, Message: "nothing is running"}
	}
	m.log.Infof("stop: %s core %s (session #%d)", describeActive(m.active), m.activeCoresLocked(), m.activations)
	m.stopTrafficLocked()
	err := m.sess.Close()
	m.sess = nil
	m.plan = engine.SessionPlan{}
	m.active, m.routing, m.routingWarnings = nil, nil, nil
	// An EXPLICIT stop is user intent — the next daemon start must not
	// restore (unlike shutdown, which keeps the record).
	if err := m.store.ClearLastSession(); err != nil {
		m.log.Warnf("clear last session: %v", err)
	}
	m.broadcastStateLocked()
	if err != nil {
		m.log.Errorf("stop session: %v", err)
		return errResp("stop session: " + err.Error())
	}
	return api.Response{Status: api.StatusStopped}
}

// shutdown closes a running session WITHOUT clearing the last-session record:
// a daemon restart restores it. Called on
// process exit only. A running installer download is aborted and waited
// for: its temp file is removed by the transfer's own deferred cleanup,
// which only runs if the process does not exit first.
func (m *manager) shutdown() {
	m.mu.Lock()
	if m.sess != nil {
		m.log.Forcef(logs.LevelInfo, "shutdown: closing the session %s core %s (session #%d); it is restored at the next start",
			describeActive(m.active), m.activeCoresLocked(), m.activations)
		m.stopTrafficLocked()
		m.sess.Close()
		m.sess = nil
	}
	cancel, done := m.updateDownloadCancel, m.updateDownloadDone
	m.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
}

// testLatency probes nodes IN-PROCESS (the Observatory generalization,
// no /debug/vars port): an ephemeral xray instance per node dials the 204
// endpoint via core.Dial and times the response. The live activation's
// profile wins; otherwise the store's active profile. Explicit names resolve
// to nodes (unknown names are skipped); nil means every node. Probes run
// concurrently; a failed/timed-out probe yields a nil latency, never an
// error for the whole request.
func (m *manager) testLatency(req api.Request) api.Response {
	m.mu.Lock()
	profileName := ""
	tunActive := false
	if m.active != nil && m.active.Profile != nil {
		profileName = *m.active.Profile
		tunActive = m.active.Tun // a live auto_redirect TUN → the probe must fwmark-exempt its dials
	}
	m.mu.Unlock()
	if profileName == "" {
		name, err := m.store.ActiveProfileName()
		if err != nil {
			return errResp(err.Error())
		}
		if name == "" {
			return errResp("no active profile to ping")
		}
		profileName = name
	}
	prof, err := m.store.LoadProfile(profileName)
	if err != nil {
		return errResp(err.Error())
	}

	// Groups have no endpoint to probe — they lower to a urltest over members,
	// each of which is pinged on its own. Skip them in either selection.
	var nodes []*store.Node
	if req.Nodes != nil {
		for _, ref := range *req.Nodes {
			if n := prof.FindNode(ref); n != nil && !n.IsGroup() {
				nodes = append(nodes, n)
			}
		}
	} else {
		for i := range prof.Nodes {
			if !prof.Nodes[i].IsGroup() {
				nodes = append(nodes, &prof.Nodes[i])
			}
		}
	}
	if len(nodes) == 0 {
		return errResp("no nodes to ping")
	}

	probeURL, probeBudget := m.probeParams()
	ctx, cancel := context.WithTimeout(context.Background(), probeBudget)
	defer cancel()

	results := make([]api.LatencyResult, len(nodes))
	sem := make(chan struct{}, latencyProbeConcurrency) // each probe spins an ephemeral core
	var wg sync.WaitGroup
	for i, n := range nodes {
		results[i] = api.LatencyResult{Node: n.DisplayName()}
		wg.Add(1)
		go func(i int, n *store.Node) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			d, err := probeNodeLatency(ctx, n, fmt.Sprintf("%d-%s", i, n.ID), probeURL, tunActive)
			if err != nil {
				return // unreachable probe: latency stays nil
			}
			ms := min(d.Milliseconds(), 65535)
			latency := uint16(ms)
			results[i].LatencyMs = &latency
		}(i, n)
	}
	wg.Wait()
	return api.Response{Status: api.StatusLatencies, Latencies: results}
}

// latencyProbeConcurrency caps how many ephemeral probe cores run at once: each
// node's probe spins a full in-process core (a sing-box box or an xray
// instance), so an unbounded sweep over a large profile would thrash. 8 keeps
// the sweep quick without a fork bomb.
const latencyProbeConcurrency = 8

// probeNodeLatency measures one node's latency through the SAME core the live
// session would dial it with — the universal probe: the ephemeral sing-box
// probe for native nodes, the ephemeral xray probe for xray-routed nodes
// (xhttp, or a node pinned to xray). tunExempt stamps the own-traffic fwmark on
// the sing-box probe when a live TUN is up (see engine.ProbeLatencySingBox).
func probeNodeLatency(ctx context.Context, n *store.Node, stubSuffix, url string, tunExempt bool) (time.Duration, error) {
	core, err := proxy.SelectCore(n.Profile(), api.CoreSingBox, n.Preferences.CoreOverride)
	if err != nil {
		return 0, err
	}
	if core == api.CoreXray {
		return engine.ProbeLatency(ctx, n.Profile(), stubSuffix, url)
	}
	return engine.ProbeLatencySingBox(ctx, n.Profile(), url, tunExempt)
}

// diagnose runs the staged diagnosis (G5) for ONE node — the named node, or
// the resolved profile's active node when none is named. Heavier than
// test_latency (it stages tcp → proxy), so it is single-node by design.
func (m *manager) diagnose(req api.Request) api.Response {
	m.mu.Lock()
	profileName := ""
	tunActive := false
	if m.active != nil && m.active.Profile != nil {
		profileName = *m.active.Profile
		tunActive = m.active.Tun // a live auto_redirect TUN → fwmark-exempt the sing-box proxy stage
	}
	m.mu.Unlock()
	if profileName == "" {
		name, err := m.store.ActiveProfileName()
		if err != nil {
			return errResp(err.Error())
		}
		if name == "" {
			return errResp("no active profile to diagnose")
		}
		profileName = name
	}
	prof, err := m.store.LoadProfile(profileName)
	if err != nil {
		return errResp(err.Error())
	}

	var node *store.Node
	if req.Node != nil && *req.Node != "" {
		if node = prof.FindNode(*req.Node); node == nil {
			return errResp(fmt.Sprintf("node %q not found in profile %q", *req.Node, profileName))
		}
	} else if node = prof.ActiveNode(); node == nil {
		return errResp("no node named and the profile has no active node")
	}
	if node.IsGroup() {
		return errResp("cannot diagnose a group; diagnose one of its members instead")
	}

	core, err := proxy.SelectCore(node.Profile(), api.CoreSingBox, node.Preferences.CoreOverride)
	if err != nil {
		return errResp(err.Error())
	}
	probeURL, probeBudget := m.probeParams()
	ctx, cancel := context.WithTimeout(context.Background(), probeBudget+tcpDiagnoseSlack)
	defer cancel()
	d := engine.DiagnoseNode(ctx, node.Profile(), core, node.ID, probeURL, tunActive)

	info := &api.DiagnosisInfo{Node: node.DisplayName(), OK: d.OK, FailedStage: string(d.FailedStage)}
	for _, s := range d.Stages {
		info.Stages = append(info.Stages, api.StageInfo{
			Stage: string(s.Stage), OK: s.OK, DurationMs: s.DurationMs, Error: s.Err,
		})
	}
	return api.Response{Status: api.StatusDiagnosis, Diagnosis: info}
}

// trafficApps reports the running session's CUMULATIVE per-app byte counts
// (the "by app" panel polls it). Counters are session-scoped — a new session
// is a new TrafficCounter, so the totals reset implicitly. No session = an
// empty list, not an error.
func (m *manager) trafficApps(req api.Request) api.Response {
	m.mu.Lock()
	defer m.mu.Unlock()
	resp := api.Response{Status: api.StatusAppTraffic, Apps: []api.AppTraffic{}}
	if m.sess == nil {
		return resp
	}
	for _, a := range m.sess.TrafficApps() {
		var byRoute map[string]api.RouteBytes
		if len(a.ByRoute) > 0 {
			byRoute = make(map[string]api.RouteBytes, len(a.ByRoute))
			for outcome, rb := range a.ByRoute {
				byRoute[outcome] = api.RouteBytes{Up: uint64(rb.Up), Down: uint64(rb.Down)}
			}
		}
		resp.Apps = append(resp.Apps, api.AppTraffic{
			Path:    a.Path,
			Up:      uint64(a.Up),
			Down:    uint64(a.Down),
			ByRoute: byRoute,
		})
	}
	return resp
}

// trafficDestinations reports the running session's per-app destination
// history (the Traffic screen's per-app detail). Like trafficApps it is
// session-scoped (a new session starts empty) and no session = an empty
// list. The history never leaves memory except through this reply: nothing
// here logs it, and no report or log download reads it.
func (m *manager) trafficDestinations(req api.Request) api.Response {
	var since int64
	if req.Since != nil {
		since = *req.Since
	}
	m.mu.Lock()
	sess := m.sess
	var snap []engine.DestinationBytes
	if sess != nil {
		snap = sess.TrafficDestinations(req.App, since)
	}
	m.mu.Unlock()
	resp := api.Response{Status: api.StatusDestinations}
	for _, d := range snap {
		kind := api.DestinationKindIP
		if d.Domain {
			kind = api.DestinationKindDomain
		}
		var byRoute map[string]api.RouteBytes
		if len(d.ByRoute) > 0 {
			byRoute = make(map[string]api.RouteBytes, len(d.ByRoute))
			for outcome, rb := range d.ByRoute {
				byRoute[outcome] = api.RouteBytes{Up: uint64(rb.Up), Down: uint64(rb.Down)}
			}
		}
		resp.Destinations = append(resp.Destinations, api.DestinationTraffic{
			App:         d.App,
			Host:        d.Host,
			Kind:        kind,
			IP:          d.IP,
			Ports:       d.Ports,
			Up:          uint64(d.Up),
			Down:        uint64(d.Down),
			ByRoute:     byRoute,
			Route:       d.Route,
			Connections: uint64(d.Connections),
			Active:      uint32(d.Active),
			Failed:      uint64(d.Failed),
			FirstSeen:   d.FirstSeen,
			LastSeen:    d.LastSeen,
		})
	}
	return resp
}

// tcpDiagnoseSlack extends the diagnosis deadline beyond the proxy-stage
// budget to leave room for the tcp stage that runs first.
const tcpDiagnoseSlack = 6 * time.Second

// restoreLastSession re-issues the persisted Activate context (names + tun
// flag — the daemon re-plans from the store, nothing else is trusted).
// Best-effort: a missing record or a failed activation leaves the daemon
// idle.
func (m *manager) restoreLastSession() {
	if s, err := m.store.LoadSettings(); err == nil && !s.RestoreOnStart {
		m.log.Infof("session restore: disabled by settings")
		return
	}
	context, err := m.store.LoadLastSession()
	if err != nil {
		m.log.Warnf("session restore: load last session: %v", err)
		return
	}
	if context == nil {
		m.log.Infof("session restore: no previous session")
		return
	}
	// By id, then by name (as sessionReconnectLocked): an older record carries
	// only the name, and a node re-added under the same name has a new id.
	node := context.NodeID
	if node == nil || context.Profile == nil {
		node = context.Node
	} else if p, err := m.store.LoadProfile(*context.Profile); err == nil && p.FindNodeByID(*node) == nil {
		node = context.Node
	}
	resp := m.activate(api.Request{
		Command: api.CmdActivate,
		Profile: context.Profile,
		Node:    node,
		Routing: context.Routing,
		Tun:     &context.Tun,
	})
	if resp.Status != api.StatusActivated {
		m.log.Errorf("session restore: failed: %s", resp.Message)
		return
	}
	m.log.Infof("session restore: previous session restored")
}

func (m *manager) status() api.Response {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sess == nil {
		return api.Response{Status: api.StatusIdle, DaemonVersion: m.version}
	}
	resp := api.Response{
		Status:          api.StatusRunning,
		DaemonVersion:   m.version,
		Entries:         m.entriesLocked(),
		Active:          m.activeCopyLocked(),
		RoutingWarnings: m.routingWarnings,
	}
	resp.ActiveNodeLive, resp.ActiveNodeLiveID = m.liveNodeLocked()
	return resp
}

// activeCopyLocked returns a copy of the persisted activation context for a
// reply or event, or nil when idle. The copy matters: replies and broadcast
// events are JSON-encoded by other goroutines after mu is released, while a
// live switch (or a subscription relabel) edits m.active in place. Callers
// hold mu.
func (m *manager) activeCopyLocked() *api.PersistedEntry {
	if m.active == nil {
		return nil
	}
	cp := *m.active
	return &cp
}

// liveNodeLocked resolves the IN-PROCESS live node's client-facing display
// name and id (no Clash API): LiveOutbound descends one group level, so when
// Auto is active this is the urltest's CURRENT member pick, not the group tag;
// the tag is the node UUID, mapped back to the display name. A single-node
// session has no selector, so the activated node is the live node by
// construction. Returns nils when nothing runs. Callers hold mu.
func (m *manager) liveNodeLocked() (name, id *string) {
	if m.sess == nil {
		return nil, nil
	}
	if live, ok := m.sess.LiveOutbound(); ok {
		if name, ok := m.plan.DisplayNameForTag(live); ok {
			return &name, &live
		}
		return &live, &live
	}
	if m.active != nil {
		return m.active.Node, m.active.NodeID
	}
	return nil, nil
}

// switchNode moves traffic to the node (id or name): LIVE via the in-process
// selector when the node is an embedded member, otherwise a re-activation
// with the stored context (xray-routed non-active nodes — v1 keeps one xray
// instance per active xray node).
func (m *manager) switchNode(req api.Request) api.Response {
	if req.Node == nil || *req.Node == "" {
		return errResp("switch_node requires a node")
	}
	ref := *req.Node

	m.mu.Lock()
	if m.sess == nil {
		m.mu.Unlock()
		return errResp("nothing is running; use activate")
	}

	// The ref is the member's UUID tag (the selector's identifier) or, from an
	// older client, its display name.
	tag, ok := ref, m.plan.IsMember(ref)
	if !ok {
		tag, ok = m.plan.MemberTagForName(ref)
	}
	if ok {
		if err := m.sess.SelectOutbound(tag); err != nil {
			m.mu.Unlock()
			return errResp("live select: " + err.Error())
		}
		// The switch is part of the activation intent: a restore must come
		// back to the node the user switched to — by its id, not its name.
		name, _ := m.plan.DisplayNameForTag(tag)
		m.log.Infof("switch: profile %q node %q -> %q mode %s core %s (live, session #%d)",
			derefOr(m.active.Profile, ""), derefOr(m.active.Node, "?"), name, modeName(m.active.Tun), activationCores(m.plan, tag), m.activations)
		m.active.Node, m.active.NodeID = &name, &tag
		m.saveLastSessionLocked()
		m.broadcastStateLocked()
		m.mu.Unlock()
		return api.Response{Status: api.StatusSwitched, Node: name}
	}

	activateReq := api.Request{
		Command: api.CmdActivate,
		Profile: m.active.Profile,
		Node:    req.Node,
		Routing: m.active.Routing,
		Tun:     &m.active.Tun,
	}
	m.mu.Unlock()

	resp := m.activate(activateReq)
	if resp.Status != api.StatusActivated {
		return resp
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active != nil && m.active.Node != nil {
		ref = *m.active.Node // reply with the display name, not the id
		m.log.Infof("switch: profile %q node -> %q mode %s core %s (re-activation, session #%d)",
			derefOr(m.active.Profile, ""), ref, modeName(m.active.Tun), m.activeCoresLocked(), m.activations)
	}
	return api.Response{Status: api.StatusSwitched, Node: ref}
}

// Snapshot is the hub's first-frame source: the current session state.
func (m *manager) Snapshot() api.Event {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.stateEventLocked()
}

func (m *manager) stateEventLocked() api.Event {
	ev := api.Event{Event: api.EventState, Active: m.activeCopyLocked()}
	if m.sess != nil {
		ev.Entries = m.entriesLocked()
		ev.ActiveNodeLive, ev.ActiveNodeLiveID = m.liveNodeLocked()
		ev.RoutingWarnings = m.routingWarnings
	}
	return ev
}

// broadcastStateLocked pushes the new State to every subscriber after a
// transition. Callers hold mu.
func (m *manager) broadcastStateLocked() {
	if m.hub != nil {
		m.hub.Broadcast(m.stateEventLocked())
	}
}

// entriesLocked describes the embedded cores: sing-box is the dispatcher
// (role Tun), xray the proxy. One Session, one uptime. Callers hold mu and a
// non-nil sess.
func (m *manager) entriesLocked() []api.CoreEntry {
	uptime := uint64(time.Since(m.startedAt).Seconds())
	return []api.CoreEntry{
		{Role: api.RoleTun, State: api.StateRunning, UptimeSecs: uptime},
		{Role: api.RoleProxy, State: api.StateRunning, UptimeSecs: uptime},
	}
}
