// The Go half of the cross-language wire-contract test (GO_DAEMON_PLAN.md §10).
//
// The canonical frames live in contract/fixtures/ at the repo root; the Dart
// half is client-flutter/test/contract_test.dart. Each side asserts the
// direction it actually speaks on the wire:
//
//	requests/      the client emits   -> Go MUST decode (asserted here)
//	responses/     Go daemon emits    -> emission pinned byte-for-byte here,
//	events/        decode pinned on the client sides
//
// Every fixture file must have a table entry below and vice versa — adding a
// verb/field without updating ALL languages' tables fails one of the suites.
package api

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

const fixtureRoot = "../../../contract/fixtures"

func ptr[T any](v T) *T { return &v }

// loadFixtures returns stem -> raw JSON for every *.json in the dir.
func loadFixtures(t *testing.T, rel string) map[string][]byte {
	t.Helper()
	dir := filepath.Join(fixtureRoot, rel)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read fixture dir %s: %v", dir, err)
	}
	out := make(map[string][]byte)
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatalf("read fixture %s: %v", e.Name(), err)
		}
		out[strings.TrimSuffix(e.Name(), ".json")] = raw
	}
	return out
}

// assertCoverage fails unless the fixture set and the expectation table name
// exactly the same cases.
func assertCoverage[T any](t *testing.T, rel string, fixtures map[string][]byte, table map[string]T) {
	t.Helper()
	var missing, orphaned []string
	for name := range fixtures {
		if _, ok := table[name]; !ok {
			missing = append(missing, name)
		}
	}
	for name := range table {
		if _, ok := fixtures[name]; !ok {
			orphaned = append(orphaned, name)
		}
	}
	sort.Strings(missing)
	sort.Strings(orphaned)
	if len(missing) > 0 {
		t.Errorf("%s: fixtures with no expectation entry: %v", rel, missing)
	}
	if len(orphaned) > 0 {
		t.Errorf("%s: expectation entries with no fixture file: %v", rel, orphaned)
	}
}

// jsonValue re-parses raw JSON into the generic interface{} tree so two
// encodings compare key-order-insensitively.
func jsonValue(t *testing.T, raw []byte) any {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, raw)
	}
	return v
}

// requestsEqual compares Requests with the raw-JSON fields (RoutingConfig,
// Group) compared semantically — their bytes keep the fixture's formatting,
// which is not part of the contract.
func requestsEqual(t *testing.T, a, b Request) bool {
	t.Helper()
	ac, bc := a.RoutingConfig, b.RoutingConfig
	ag, bg := a.Group, b.Group
	a.RoutingConfig, b.RoutingConfig = nil, nil
	a.Group, b.Group = nil, nil
	if !reflect.DeepEqual(a, b) {
		return false
	}
	return rawEqual(t, ac, bc) && rawEqual(t, ag, bg)
}

// rawEqual compares two raw-JSON fields semantically (nil-aware).
func rawEqual(t *testing.T, a, b json.RawMessage) bool {
	t.Helper()
	if (a == nil) != (b == nil) {
		return false
	}
	if a == nil {
		return true
	}
	return reflect.DeepEqual(jsonValue(t, a), jsonValue(t, b))
}

// sharedRequests is what the Dart client emits; its exact serializer output
// is pinned on the Dart side. The Go daemon must decode every one of these.
var sharedRequests = map[string]Request{
	"activate_full":      {Command: CmdActivate, Profile: ptr("home"), Node: ptr("tokyo"), Routing: ptr("split"), Tun: ptr(true)},
	"activate_defaults":  {Command: CmdActivate, Tun: ptr(false)},
	"stop_role":          {Command: CmdStop, Role: ptr(RoleTun)},
	"stop_all":           {Command: CmdStop},
	"status":             {Command: CmdStatus},
	"switch_node":        {Command: CmdSwitchNode, Node: ptr("osaka")},
	"test_latency_nodes": {Command: CmdTestLatency, Nodes: ptr([]string{"tokyo", "osaka"})},
	"test_latency_all":   {Command: CmdTestLatency},
	"subscribe":          {Command: CmdSubscribe},

	// The store/diagnose/settings verbs (promoted from go/** at P0).
	"list_profiles":             {Command: CmdListProfiles},
	"create_profile":            {Command: CmdCreateProfile, Profile: ptr("work")},
	"delete_profile":            {Command: CmdDeleteProfile, Profile: ptr("old")},
	"set_active_profile":        {Command: CmdSetActiveProfile, Profile: ptr("main")},
	"list_nodes":                {Command: CmdListNodes, Profile: ptr("main")},
	"select_node":               {Command: CmdSelectNode, Node: ptr("3f2a")},
	"add_node":                  {Command: CmdAddNode, URL: ptr("vless://00000000-0000-0000-0000-000000000000@example.com:443?security=reality&sni=cdn.example.com&pbk=KEY&fp=chrome&type=tcp#Grimnir")},
	"remove_node":               {Command: CmdRemoveNode, Node: ptr("3f2a")},
	"set_node_prefs_pin":        {Command: CmdSetNodePrefs, Node: ptr("3f2a"), CoreOverride: ptr(CoreXray)},
	"set_node_prefs_clear":      {Command: CmdSetNodePrefs, Node: ptr("3f2a")},
	"list_subscriptions":        {Command: CmdListSubs},
	"add_subscription":          {Command: CmdAddSub, URL: ptr("https://example.com/sub"), Name: ptr("main"), AllowInvalidCerts: ptr(true), Format: ptr("xray")},
	"refresh_subscriptions_all": {Command: CmdRefreshSubs},
	"refresh_subscriptions_one": {Command: CmdRefreshSubs, Sub: ptr("main")},
	"remove_subscription":       {Command: CmdRemoveSub, Sub: ptr("main")},
	"update_subscription":       {Command: CmdUpdateSub, Sub: ptr("main"), Name: ptr("Main (EU)"), URL: ptr("https://example.com/sub2"), Enabled: ptr(false), AllowInvalidCerts: ptr(true), UpdateIntervalSec: ptr(uint32(43200)), Format: ptr("sing-box")},
	"list_routing":              {Command: CmdListRouting},
	"select_routing":            {Command: CmdSelectRouting, Routing: ptr("basic")},
	"get_routing":               {Command: CmdGetRouting, Routing: ptr("r1")},
	"upsert_routing":            {Command: CmdUpsertRouting, RoutingConfig: json.RawMessage(`{"id":"r1","name":"basic","rule_sets":[],"rules":[],"default_target":"DefaultProxy"}`)},
	"upsert_group":              {Command: CmdUpsertGroup, Group: json.RawMessage(`{"name":"My Auto","members":["3f2a","9b1c"],"probe":{"interval_sec":180}}`)},
	"get_group":                 {Command: CmdGetGroup, Node: ptr("Auto")},
	"get_node":                  {Command: CmdGetNode, Node: ptr("Tokyo")},
	"remove_routing":            {Command: CmdRemoveRouting, Routing: ptr("r1")},
	"routing_schema":            {Command: CmdRoutingSchema},
	"diagnose":                  {Command: CmdDiagnose, Node: ptr("tokyo")},
	"traffic_apps":              {Command: CmdTrafficApps},
	"traffic_destinations":      {Command: CmdTrafficDestinations, App: ptr("/usr/bin/firefox"), Since: ptr(int64(1796983200000))},
	"traffic_destinations_all":  {Command: CmdTrafficDestinations},
	"doctor":                    {Command: CmdDoctor},
	"doctor_node":               {Command: CmdDoctor, Node: ptr("osaka-hy2")},
	"doctor_nodes":              {Command: CmdDoctorNodes},
	"network_report":            {Command: CmdNetworkReport},
	"forwarding_check":          {Command: CmdForwardingCheck},
	"get_settings":              {Command: CmdGetSettings},
	"check_update":              {Command: CmdCheckUpdate},
	"check_update_force":        {Command: CmdCheckUpdate, Force: true},
	"download_update":           {Command: CmdDownloadUpdate},
	"apply_update":              {Command: CmdApplyUpdate},
	"log_history":               {Command: CmdLogHistory, LogLimit: ptr(3000)},
	"log_history_default":       {Command: CmdLogHistory},
	"log_files":                 {Command: CmdLogFiles},
	"log_read":                  {Command: CmdLogRead, LogFile: ptr("daemon-20261210T101500Z.log"), LogOffset: ptr(int64(1048576))},
	"log_read_start":            {Command: CmdLogRead, LogFile: ptr("daemon-20261210T101500Z.log")},
	// An older client: no diagnostics key → nil (the daemon keeps the stored
	// value).
	"set_settings": {Command: CmdSetSettings, Settings: setSettingsDoc()},
	"set_settings_diagnostics": {Command: CmdSetSettings, Settings: func() *Settings {
		s := setSettingsDoc()
		s.Diagnostics = &DiagnosticsSettings{ControlSNIs: []string{"example.org", "www.example.net"}, BulkURL: "https://example.com/bulk.bin"}
		return s
	}()},
}

func setSettingsDoc() *Settings {
	return &Settings{
		LogLevel:  "warn",
		IPVersion: "v4",
		DNS: DNSSettings{
			Servers:   []DNSServer{{Type: "udp", Address: "1.1.1.1"}},
			Strategy:  "ipv4_only",
			ViaTunnel: true,
		},
		LanBypass:             LanBypass{Enabled: true, CIDRs: []string{"10.0.0.0/8", "192.168.0.0/16"}},
		RestoreOnStart:        false,
		SubscriptionUserAgent: "clash-verge/1.7",
		SocksPort:             1080,
		Tun:                   TunSettings{MTU: 9000, Stack: "system", StrictRoute: false},
		LatencyProbe:          ProbeSettings{URL: "https://cp.cloudflare.com/generate_204", BudgetSecs: 20},
		AutoUpdate:            true,
		UpdateViaTunnel:       false,
		UpdateViaDirect:       true,
	}
}

// defaultSettingsDoc mirrors store.DefaultSettings — what a fresh daemon
// returns from get_settings (the store package owns the real constructor;
// this literal is the CONTRACT pin of the default document's shape). It pins
// the non-Windows default: RestoreOnStart defaults OFF on Windows, but the
// wire SHAPE is identical, so the fixture (and this test, host-run) stays ON.
func defaultSettingsDoc() *Settings {
	return &Settings{
		LogLevel:  "info",
		IPVersion: "both",
		DNS:       DNSSettings{Strategy: "prefer_ipv4", Servers: []DNSServer{{Type: "tls", Address: "8.8.8.8"}}},
		LanBypass: LanBypass{Enabled: true, CIDRs: []string{
			"169.254.0.0/16", "fc00::/7", "fe80::/10",
		}},
		RestoreOnStart:        true,
		SubscriptionUserAgent: "v2rayN/6.23",
		SocksPort:             10808,
		Tun:                   TunSettings{MTU: 1500, Stack: "mixed", StrictRoute: true},
		LatencyProbe:          ProbeSettings{URL: "https://www.gstatic.com/generate_204", BudgetSecs: 45},
		AutoUpdate:            true,
		UpdateViaTunnel:       true,
		UpdateViaDirect:       true,
		Diagnostics:           &DiagnosticsSettings{ControlSNIs: []string{}},
	}
}

// routingSchemaLinuxDoc is the CONTRACT pin of the routing_schema reply for
// goos=linux — an explicit literal, NOT routing.SchemaFor(runtime.GOOS):
// platform-independent (the windows/darwin CI runners pin the same bytes) and
// no internal/routing import (this file is package api; routing imports api,
// so that would be an import cycle). The SchemaFor("linux")-matches-the-
// fixture cross-check lives in internal/routing/schema_test.go.
func routingSchemaLinuxDoc() *RoutingSchema {
	c := func(key, kind, hint string, supported bool) ConditionSpec {
		return ConditionSpec{Key: key, Kind: kind, Hint: hint, Supported: supported}
	}
	return &RoutingSchema{
		Conditions: []ConditionSpec{
			c("inbound", "strings", "inbound listener tags", true),
			c("ip_version", "number", "4 or 6", true),
			c("network", "strings", "tcp / udp", true),
			c("auth_user", "strings", "SOCKS auth users", true),
			c("protocol", "strings", "sniffed protocol: tls / http / quic / dns / ssh / …", true),
			c("client", "strings", "connection client type", true),
			c("domain", "strings", "exact domains", true),
			c("domain_suffix", "strings", "e.g. .youtube.com", true),
			c("domain_keyword", "strings", "substrings, e.g. google", true),
			c("domain_regex", "strings", "regular expressions", true),
			c("source_ip_cidr", "strings", "source CIDRs, e.g. 10.0.0.0/8", true),
			c("source_ip_is_private", "bool", "source address is non-public", true),
			c("ip_cidr", "strings", "destination CIDRs", true),
			c("ip_is_private", "bool", "destination address is non-public", true),
			c("source_port", "ports", "source ports, e.g. 12345", true),
			c("source_port_range", "strings", "ranges, e.g. 1000:2000", true),
			c("port", "ports", "destination ports, e.g. 80 443", true),
			c("port_range", "strings", "ranges, e.g. 8000:8080", true),
			c("clash_mode", "string", "rule/global/direct mode tag", true),
			c("rule_set", "strings", "rule-set tags defined in this config", true),
			c("rule_set_ip_cidr_match_source", "bool", "match rule-set IPs against the SOURCE address", true),
			c("invert", "bool", "negate this rule's conditions", true),
			c("process_name", "strings", "process executable name, e.g. firefox", true),
			c("process_path", "strings", "full executable path", true),
			c("process_path_regex", "strings", "path regular expressions", true),
			c("user", "strings", "OS user name", true),
			c("user_id", "numbers", "OS numeric uid", true),
			c("package_name", "strings", "Android package, e.g. org.mozilla.firefox", false),
			c("wifi_ssid", "strings", "current Wi-Fi SSID", false),
			c("wifi_bssid", "strings", "current Wi-Fi BSSID", false),
			c("network_type", "strings", "wifi / cellular / ethernet / other", false),
			c("network_is_expensive", "bool", "metered/expensive network", false),
			c("network_is_constrained", "bool", "constrained network (iOS)", false),
		},
		Targets:        []string{"DefaultProxy", "Direct", "Block", "Node"},
		RuleSetFormats: []string{"binary", "source"},
	}
}

// sharedResponses is what the Go daemon emits. The fixture must equal
// json.Marshal of the value EXACTLY (modulo key order) — these bytes are
// what the Dart client will parse.
var sharedResponses = map[string]Response{
	"started":      {Status: StatusStarted, Message: "cores started", Role: ptr(RoleTun)},
	"stopped_bare": {Status: StatusStopped},
	"running_full": {
		Status:        StatusRunning,
		DaemonVersion: "v0.1.0",
		Entries: []CoreEntry{
			{Role: RoleTun, State: StateRunning, UptimeSecs: 42},
			{Role: RoleProxy, State: StateRunning, UptimeSecs: 42},
		},
		Active:          &PersistedEntry{Profile: ptr("main"), Node: ptr("Grimnir [VLESS - tcp]"), Routing: ptr("basic")},
		ActiveNodeLive:  ptr("Grimnir [VLESS - tcp]"),
		RoutingWarnings: []string{"routing \"basic\" rule 2: node 55555555-5555-5555-5555-555555555555 no longer exists in the profile; using the active node instead"},
	},
	"running_no_context": {
		Status:        StatusRunning,
		DaemonVersion: "v0.1.0",
		Entries:       []CoreEntry{{Role: RoleProxy, State: StateRunning, UptimeSecs: 5}},
	},
	// The active node is a group ("Auto"); active_node_live is the urltest's
	// current member pick, DIFFERING from the group name — the "Auto -> now X"
	// state the client's badge keys on.
	"running_group": {
		Status:        StatusRunning,
		DaemonVersion: "v0.1.0",
		Entries: []CoreEntry{
			{Role: RoleTun, State: StateRunning, UptimeSecs: 42},
			{Role: RoleProxy, State: StateRunning, UptimeSecs: 42},
		},
		Active:           &PersistedEntry{Profile: ptr("main"), Node: ptr("Auto"), NodeID: ptr("9c1e"), Routing: ptr("basic")},
		ActiveNodeLive:   ptr("Frankfurt"),
		ActiveNodeLiveID: ptr("3f2a"),
	},
	"activated": {
		Status: StatusActivated,
		Entries: []CoreEntry{
			{Role: RoleTun, State: StateRunning, UptimeSecs: 0},
			{Role: RoleProxy, State: StateRunning, UptimeSecs: 0},
		},
	},
	"idle":     {Status: StatusIdle, DaemonVersion: "v0.1.0"},
	"switched": {Status: StatusSwitched, Node: "osaka"},
	"latencies": {
		Status: StatusLatencies,
		Latencies: []LatencyResult{
			{Node: "Grimnir [VLESS - tcp]", LatencyMs: ptr(uint16(58))},
			{Node: "osaka"},
		},
	},
	"ok":          {Status: StatusOk, Message: "removed"},
	"ok_add_node": {Status: StatusOk, Message: "node added", Node: "node-3f2a"},
	"error":       {Status: StatusError, Message: "no such node: osaka"},

	"profiles": {Status: StatusProfiles, Profiles: []string{"main", "work"}, ActiveProfile: ptr("main")},
	"nodes": {Status: StatusNodes, Nodes: []NodeInfo{
		{ID: "3f2a", Name: "Grimnir [VLESS - tcp]", SubID: ptr("s1"), CoreOverride: ptr(CoreXray), Protocol: "vless", Transport: "tcp", Security: "reality", Port: 443, Active: true, EligibleCores: []CoreType{CoreSingBox, CoreXray}},
		{ID: "9b1c", Name: "osaka", Protocol: "vless", Transport: "xhttp", Security: "reality", Port: 8443, Active: false, EligibleCores: []CoreType{CoreXray}},
		{ID: "g4d1", Name: "Auto", SubID: ptr("s1"), Active: false, EligibleCores: []CoreType{}, Kind: NodeKindGroup, Members: []string{"3f2a"}},
	}},
	"subscriptions": {Status: StatusSubscriptions, Subscriptions: []SubscriptionInfo{
		{ID: "s1", Name: "main", URL: "https://example.com/sub", Enabled: true, AllowInvalidCerts: false, LastUpdated: "2026-06-10T12:00:00Z", NodeCount: 42, Format: "auto", UpdateIntervalSec: 28800},
		{ID: "s2", Name: "backup", URL: "https://example.com/sub2", Enabled: false, AllowInvalidCerts: true, LastUpdated: "2026-06-09T12:00:00Z", NodeCount: 0, Format: "links", UpdateIntervalSec: 86400, LastError: "subscription fetch: HTTP 503"},
	}},
	"refreshed": {Status: StatusRefreshed, Refreshed: []RefreshInfo{
		{Name: "main", Count: 42, Added: 2, Removed: 1, Format: "xray", Entries: 45, Duplicates: 2, Unrecognized: 1},
		{Name: "backup", Count: 17, Skipped: true},
		{Name: "dead", Count: 0, Error: "fetch: status 502"},
	}},
	"routing": {Status: StatusRouting, Routing: []RoutingInfo{
		{ID: "r1", Name: "basic", Rules: 4, RuleSets: 2, Active: true},
		{ID: "r2", Name: "(default)", Rules: 0, RuleSets: 0, Active: false},
	}},
	// The RawMessage must byte-match the fixture's payload (the round-trip
	// check compares raw bytes; the daemon emits whatever json.Marshal of the
	// stored config produced).
	"routing_config": {Status: StatusRoutingConfig, RoutingConfig: json.RawMessage(`{"id": "r1", "name": "basic", "rule_sets": [], "rules": [{"target": "DefaultProxy", "domain_keyword": ["example.com"]}], "default_target": "Direct"}`)},
	// get_group's read half: the stored spec's bytes must byte-match the fixture
	// (the round-trip check compares the raw payload).
	"group_config": {Status: StatusGroupConfig, GroupConfig: json.RawMessage(`{"name": "Auto", "all_of_sub": "s1", "probe": {"interval_sec": 180}}`)},
	// get_node's read half: {name, protocol, profile:{…full config…}}; the
	// payload bytes must byte-match the fixture (round-trip compares the raw).
	"node_config":    {Status: StatusNodeConfig, NodeConfig: json.RawMessage(`{"name": "Tokyo", "protocol": "vless", "profile": {"server_name": "Tokyo", "uuid": "00000000-0000-0000-0000-000000000001", "address": "198.51.100.7", "port": 443, "encryption": "none", "security": {"kind": "reality", "reality": {"sni": "example.com", "fp": "chrome", "pbk": "AAAABBBBCCCCDDDDEEEEFFFFGGGGHHHH", "sid": "01ab"}}, "transport": {"kind": "tcp"}}}`)},
	"routing_schema": {Status: StatusRoutingSchema, RoutingSchema: routingSchemaLinuxDoc()},
	"diagnosis":      {Status: StatusDiagnosis, Diagnosis: diagnosisDoc()},
	"app_traffic": {Status: StatusAppTraffic, Apps: []AppTraffic{
		{Path: "/usr/bin/firefox", Up: 524288, Down: 8388608, ByRoute: map[string]RouteBytes{
			"direct": {Up: 32768, Down: 262144},
			"proxy":  {Up: 491520, Down: 8126464},
		}},
		{Path: "/usr/lib/telegram/telegram", Up: 16384, Down: 131072, ByRoute: map[string]RouteBytes{
			"proxy": {Up: 16384, Down: 131072},
		}},
	}},
	"destinations": {Status: StatusDestinations, Destinations: []DestinationTraffic{
		{
			App: "/usr/bin/firefox", Host: "www.example.com", Kind: DestinationKindDomain, IP: "203.0.113.10",
			Ports: []uint16{443}, Up: 49152, Down: 1048576,
			ByRoute: map[string]RouteBytes{
				"direct": {Up: 4096, Down: 65536},
				"proxy":  {Up: 45056, Down: 983040},
			},
			Route: "proxy", Connections: 7, Active: 2, Failed: 1,
			FirstSeen: 1796983200000, LastSeen: 1796983500000,
		},
		{
			App: "/usr/bin/firefox", Host: "198.51.100.7", Kind: DestinationKindIP,
			Ports: []uint16{443, 8443}, Up: 1200, Down: 0,
			ByRoute: map[string]RouteBytes{"blocked": {Up: 1200, Down: 0}},
			Route:   "blocked", Connections: 3, Active: 0, Failed: 3,
			FirstSeen: 1796983260000, LastSeen: 1796983380000,
		},
		{
			App: "", Host: "example.org", Kind: DestinationKindDomain,
			Up: 512, Down: 2048,
			ByRoute: map[string]RouteBytes{"direct": {Up: 512, Down: 2048}},
			Route:   "direct", Connections: 1, FirstSeen: 1796983210000, LastSeen: 1796983215000,
		},
	}},
	"destinations_empty": {Status: StatusDestinations},
	"doctor_report": {Status: StatusDoctorReport, Checks: []DoctorCheck{
		{
			ID:      "internet",
			Title:   "Internet connectivity",
			Status:  "warn",
			Summary: "Online over IPv6 only.",
			Details: []string{
				"IPv4: unreachable (dial tcp4 1.1.1.1:443: connect: network is unreachable)",
				"IPv6: reachable",
				"DNS resolver: answers A and AAAA",
				`DNS strategy is "prefer_ipv4" but only IPv6 is reachable.`,
			},
			Remedy: &DoctorRemedy{Summary: "Switch DNS strategy to prefer IPv6", DNSStrategy: "prefer_ipv6"},
		},
		{
			ID:      "resolvers",
			Title:   "DNS resolvers",
			Status:  "warn",
			Summary: "Resolver DoT 8.8.8.8 is unreachable.",
			Details: []string{
				"DoT 8.8.8.8: blocked (dial tcp 8.8.8.8:853: i/o timeout)",
				"DoT 1.1.1.1: reachable — verified cloudflare-dns.com",
			},
			Remedy: &DoctorRemedy{
				Summary: "Make 1.1.1.1 the primary resolver",
				DNSServers: []DNSServer{
					{Type: "tls", Address: "1.1.1.1"},
					{Type: "tls", Address: "8.8.8.8"},
				},
			},
		},
		clockCheckDoc(),
	}, Diagnosis: doctorDiagnosisDoc()},
	// The update_status ladder: nothing available -> available (artifact
	// attached, no download yet) -> downloading (the only reply that carries
	// the byte counters) -> downloaded (the counters are pinned OMITTED
	// again) -> verified (the only reply that carries setup_path).
	"update_status_none": {Status: StatusUpdateStatus, UpdateStatus: &UpdateStatus{
		CheckedAt: "2026-08-27T12:00:00Z", CurrentVersion: "v1.2.3", Transport: "tunnel",
	}},
	"update_status_available": {Status: StatusUpdateStatus, UpdateStatus: &UpdateStatus{
		CheckedAt: "2026-08-27T12:00:00Z", CurrentVersion: "v1.0.0", Available: true,
		LatestVersion: "v1.2.3", NotesURL: "https://example.com/iron-link/notes/v1.2.3",
		Artifact: updateArtifactDoc(), Transport: "tunnel",
	}},
	"update_status_downloading": {Status: StatusUpdateStatus, UpdateStatus: &UpdateStatus{
		CheckedAt: "2026-08-27T12:00:00Z", CurrentVersion: "v1.0.0", Available: true,
		LatestVersion: "v1.2.3", NotesURL: "https://example.com/iron-link/notes/v1.2.3",
		Artifact: updateArtifactDoc(), DownloadState: "downloading",
		DownloadReceived: 4194304, DownloadTotal: 12345678, Transport: "tunnel",
	}},
	"update_status_downloaded": {Status: StatusUpdateStatus, UpdateStatus: &UpdateStatus{
		CheckedAt: "2026-08-27T12:00:00Z", CurrentVersion: "v1.0.0", Available: true,
		LatestVersion: "v1.2.3", NotesURL: "https://example.com/iron-link/notes/v1.2.3",
		Artifact: updateArtifactDoc(), DownloadState: "downloaded", Transport: "tunnel",
	}},
	"update_status_verified": {Status: StatusUpdateStatus, UpdateStatus: &UpdateStatus{
		CheckedAt: "2026-08-27T12:00:00Z", CurrentVersion: "v1.0.0", Available: true,
		LatestVersion: "v1.2.3", NotesURL: "https://example.com/iron-link/notes/v1.2.3",
		Artifact: updateArtifactDoc(), DownloadState: "verified",
		SetupPath: `C:\ProgramData\iron-link\updates\iron-link-1.2.3-windows-amd64-setup.exe`,
		Transport: "tunnel",
	}},

	"settings": {Status: StatusSettings, Settings: defaultSettingsDoc()},

	// The log verbs: history (oldest first; the empty reply omits the list),
	// the file list (oldest first), one read chunk (byte offsets).
	"log_history": {Status: StatusLogHistory, LogLines: []LogLine{
		{Seq: 41, Ts: "2026-12-10T10:15:00.123Z", Level: "info", Source: "daemon", Message: `activate: profile "Home" node "node-a" mode tun core sing-box (session #3)`},
		{Seq: 42, Ts: "2026-12-10T10:15:01.004Z", Level: "warn", Source: "xray", Message: "proxy/vless/outbound: failed to find an available destination"},
		{Seq: 43, Ts: "2026-12-10T10:15:01.250Z", Level: "error", Source: "sing-box", Message: "[3712 1.2s] outbound/vless[node-a]: dial tcp 198.51.100.7:443: i/o timeout"},
	}},
	"log_history_empty": {Status: StatusLogHistory},
	"log_files": {Status: StatusLogFiles, LogFiles: []LogFile{
		{Name: "daemon-20261209T081200Z.log", Size: 5242712},
		{Name: "daemon-20261210T101500Z.log", Size: 183204},
	}},
	"log_chunk": {Status: StatusLogChunk, LogChunk: &LogChunk{
		Name: "daemon-20261210T101500Z.log", Offset: 1048576, NextOffset: 1048707, EOF: true,
		Data: "2026-12-10T10:15:00.123Z INFO  daemon   activate: profile \"Home\" node \"node-a\"\n2026-12-10T10:15:01.004Z WARN  xray     dial failed\n",
	}},
	"settings_needs_reactivation": {Status: StatusSettings, Settings: func() *Settings {
		s := defaultSettingsDoc()
		s.SocksPort = 1080
		return s
	}(), NeedsReactivation: true},
}

// updateArtifactDoc mirrors internal/update's fixture manifest artifact —
// the shape the daemon copies out of a verified check result.
func updateArtifactDoc() *UpdateArtifact {
	return &UpdateArtifact{
		OS: "windows", Arch: "amd64", Kind: "installer",
		Name: "iron-link-1.2.3-windows-amd64-setup.exe", Size: 12345678,
		SHA256: "50d858e0985ecc7f60418aaf0cc5ab587f42c2570a884095a9e8ccacd0f6545c",
	}
}

var sharedEvents = map[string]Event{
	"subscription_updated":      {Event: EventSubscriptionUpdated, SubID: "s1", Added: 3, Removed: 1, Total: 42, Format: "xray"},
	"subscription_updated_zero": {Event: EventSubscriptionUpdated, SubID: "s1", Total: 42},
	"core_error":                {Event: EventCoreError, Role: ptr(RoleProxy), Stage: "start", Message: "xray: invalid config"},

	"update_available":     {Event: EventUpdateAvailable, Version: "v1.2.3", NotesURL: "https://example.com/iron-link/notes/v1.2.3", Kind: "installer"},
	"update_progress":      {Event: EventUpdateProgress, DownloadReceived: 4194304, DownloadTotal: 12345678, State: "downloading"},
	"update_progress_done": {Event: EventUpdateProgress, DownloadReceived: 12345678, DownloadTotal: 12345678, State: "downloaded"},

	"state_idle": {Event: EventState},
	"state_running": {
		Event: EventState,
		Entries: []CoreEntry{
			{Role: RoleTun, State: StateRunning, UptimeSecs: 0},
			{Role: RoleProxy, State: StateRunning, UptimeSecs: 0},
		},
		Active:           &PersistedEntry{Profile: ptr("main"), Node: ptr("Grimnir [VLESS - tcp]"), NodeID: ptr("3f2a"), Routing: ptr("basic")},
		ActiveNodeLive:   ptr("Grimnir [VLESS - tcp]"),
		ActiveNodeLiveID: ptr("3f2a"),
		RoutingWarnings:  []string{"routing \"basic\" rule 2: node 55555555-5555-5555-5555-555555555555 no longer exists in the profile; using the active node instead"},
	},
	"traffic":      {Event: EventTraffic, Up: ptr(uint64(4096)), Down: ptr(uint64(1048576))},
	"traffic_zero": {Event: EventTraffic, Up: ptr(uint64(0)), Down: ptr(uint64(0))},
	"log":          {Event: EventLog, Level: "warning", Message: "outbound timeout"},
	"log_full":     {Event: EventLog, Seq: 42, Ts: "2026-12-10T10:15:01.004Z", Level: "warn", Source: "xray", Message: "proxy/vless/outbound: failed to find an available destination"},
}

func testDecodeRequests(t *testing.T, rel string, table map[string]Request) {
	fixtures := loadFixtures(t, rel)
	assertCoverage(t, rel, fixtures, table)
	for name, raw := range fixtures {
		want, ok := table[name]
		if !ok {
			continue
		}
		var got Request
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Errorf("%s/%s: decode failed: %v", rel, name, err)
			continue
		}
		if !requestsEqual(t, got, want) {
			t.Errorf("%s/%s: decoded %+v, want %+v", rel, name, got, want)
		}
	}
}

func testEmitExact[T any](t *testing.T, rel string, table map[string]T) {
	fixtures := loadFixtures(t, rel)
	assertCoverage(t, rel, fixtures, table)
	for name, raw := range fixtures {
		want, ok := table[name]
		if !ok {
			continue
		}
		// The daemon's emission must be exactly the fixture bytes (modulo
		// key order) — this is what the other language's decoder is fed.
		emitted, err := json.Marshal(want)
		if err != nil {
			t.Errorf("%s/%s: marshal failed: %v", rel, name, err)
			continue
		}
		if !reflect.DeepEqual(jsonValue(t, emitted), jsonValue(t, raw)) {
			t.Errorf("%s/%s: emission drifted from fixture\nemitted: %s\nfixture: %s", rel, name, emitted, strings.TrimSpace(string(raw)))
		}
		// And the daemon must decode its own emission back to the same value
		// (guards against asymmetric tags like a missing json name).
		got := new(T)
		if err := json.Unmarshal(raw, got); err != nil {
			t.Errorf("%s/%s: decode failed: %v", rel, name, err)
			continue
		}
		if !reflect.DeepEqual(*got, want) {
			t.Errorf("%s/%s: round-trip drifted: %+v, want %+v", rel, name, *got, want)
		}
	}
}

func TestContractSharedRequests(t *testing.T) { testDecodeRequests(t, "requests", sharedRequests) }

func TestContractSharedResponses(t *testing.T) { testEmitExact(t, "responses", sharedResponses) }

func TestContractSharedEvents(t *testing.T) { testEmitExact(t, "events", sharedEvents) }
