package api

// The diagnosis-ladder fixtures (responses/diagnosis.json and the diagnosis
// + clock row of responses/doctor_report.json) as Go literals.

const (
	fixtureTLSResetErr  = "read tcp [2001:db8::2]:50000->[2001:db8::1]:443: read: connection reset by peer"
	fixtureFreezeHint   = "This is the \"16 KB freeze\": the handshake gets through but the provider cuts the flow after the first kilobytes (throttling of the node's address or its hosting network). Use a node on another network or address."
	fixturePerFlowHint  = "1 of 5 connects to [2001:db8::1]:443 failed: the path drops some flows and not others (per-flow blocking of a partially filtered range), or the server is overloaded. Expect stalls and retries."
	fixtureSNIFiltering = "The network filters this node's SNI cdn.example.com; example.org passes. Use a node with another SNI (front domain)."
)

func diagnosisDoc() *DiagnosisInfo {
	return &DiagnosisInfo{
		Node: "tokyo", OK: false, FailedStage: "bulk",
		Verdict: "Traffic does not flow (bulk): " + fixtureFreezeHint,
		Core:    "Xray",
		Stages: []StageInfo{
			{Stage: "config", OK: true, Status: "ok", DurationMs: 2, Detail: "xray accepts the node's configuration."},
			{
				Stage: "tcp", OK: true, Status: "warn", DurationMs: 31,
				Detail: "Connected to [2001:db8::1]:443 in 31 ms; 4/5 repeated connects succeeded.",
				Hint:   fixturePerFlowHint,
				Attempts: []StageAttempt{
					{Target: "[2001:db8::1]:443", Family: "ipv6", Status: "ok", DurationMs: 31},
					{Target: "198.51.100.7:443", Family: "ipv4", Status: "fail", DurationMs: 5000, Error: "dial tcp 198.51.100.7:443: i/o timeout", ErrorKind: "timeout"},
					{Target: "203.0.113.9:443", Family: "ipv4", Status: "skipped", Note: "this device has no IPv4 route"},
				},
				Metrics: map[string]int64{"successes": 4, "tries": 5},
			},
			{
				Stage: "tls", OK: true, Status: "warn", DurationMs: 5001,
				Detail: "TLS to [2001:db8::1]:443 with sni=cdn.example.com fails.",
				Hint:   fixtureTLSDowngraded + fixtureSNIFiltering,
				Attempts: []StageAttempt{
					{Target: "sni=cdn.example.com", Status: "fail", DurationMs: 5001, Error: fixtureTLSResetErr, ErrorKind: "reset"},
					{Target: "no SNI", Status: "fail", DurationMs: 40, Error: "remote error: tls: handshake failure", ErrorKind: "tls_alert"},
					{Target: "sni=example.org", Status: "ok", DurationMs: 62, Note: "certificate: example.org"},
				},
			},
			{Stage: "proxy", OK: true, Status: "ok", DurationMs: 180, Detail: "A request through xray returned in 180 ms."},
			{
				Stage: "bulk", OK: false, Status: "fail", DurationMs: 6400,
				Error:   "no progress for 5s after 16384 bytes",
				Detail:  "The download froze at 16 KB.",
				Hint:    fixtureFreezeHint,
				Metrics: map[string]int64{"bytes": 16384, "target_bytes": 524288, "bytes_per_sec": 2560, "stalled_at": 16384},
			},
		},
	}
}

func clockCheckDoc() DoctorCheck {
	return DoctorCheck{
		ID: "clock", Title: "Device clock", Status: "warn",
		Summary: "The device clock is 45s behind the reference; past 2 minutes REALITY, TLS and Hysteria handshakes fail. Sync the clock.",
		Details: []string{
			"Reference: www.example.com (HTTPS Date header, direct connection, round trip 84 ms)",
			"Measured offset: -45s",
		},
	}
}

func doctorDiagnosisDoc() *DiagnosisInfo {
	return &DiagnosisInfo{
		Node: "osaka-hy2", OK: true, Verdict: "Node works: 95 ms, 4.20 MB/s", Core: "SingBox",
		Stages: []StageInfo{
			{Stage: "config", OK: true, Status: "ok", DurationMs: 1, Detail: "sing-box accepts the node's configuration."},
			{Stage: "tcp", OK: false, Status: "skipped", Detail: "QUIC node: there is no TCP front; the proxy stage tests reachability"},
			{Stage: "tls", OK: false, Status: "skipped", Detail: "QUIC node: its TLS runs inside QUIC"},
			{Stage: "proxy", OK: true, Status: "ok", DurationMs: 95, Detail: "A request through sing-box returned in 95 ms."},
			{
				Stage: "bulk", OK: true, Status: "ok", DurationMs: 119,
				Detail:  "Downloaded 512 KB in 119 ms (4.20 MB/s).",
				Metrics: map[string]int64{"bytes": 524288, "target_bytes": 524288, "bytes_per_sec": 4404019},
			},
		},
	}
}

const fixtureTLSDowngraded = "The test handshake was cut, but the tunnel's own handshake passed: " +
	"the network filters this TLS fingerprint, not the node. "
