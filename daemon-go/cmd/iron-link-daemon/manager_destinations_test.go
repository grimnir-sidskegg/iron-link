package main

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"ironlink/daemon/internal/api"
)

// destinations polls traffic_destinations.
func (e *stressEnv) destinations(app *string, since *int64) []api.DestinationTraffic {
	e.tb.Helper()
	return e.mustOK(api.Request{Command: api.CmdTrafficDestinations, App: app, Since: since}, api.StatusDestinations).Destinations
}

// waitDestination polls until match finds an entry (the counters fold as the
// copy loops wind down), failing after a few seconds.
func (e *stressEnv) waitDestination(t *testing.T, what string, match func(api.DestinationTraffic) bool) api.DestinationTraffic {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var last []api.DestinationTraffic
	for time.Now().Before(deadline) {
		last = e.destinations(nil, nil)
		for _, d := range last {
			if match(d) {
				return d
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s: no matching destination; got %+v", what, last)
	return api.DestinationTraffic{}
}

// TestTrafficDestinationsEndToEnd runs real traffic through a SOCKS-mode
// session (in-process xray server, HTTP target on 127.0.0.1) and checks that
// traffic_destinations reports it: the destination by IP, a sniffed HTTP Host
// as a domain entry, a connection that never got a reply as failed, the since
// filter, and a fresh (empty) history for the next session.
func TestTrafficDestinationsEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("end-to-end session test: skipped in -short mode")
	}
	e := newStressEnv(t, 256<<10)

	// No session: an empty reply, not an error (mirrors traffic_apps).
	if got := e.destinations(nil, nil); len(got) != 0 {
		t.Fatalf("idle daemon returned destinations: %+v", got)
	}

	e.activate(nodeNative)
	start := time.Now().UnixMilli()
	c, tr := e.client(10*time.Second, false)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// 1. Plain request: the destination is the target's IP.
	if err := fetch(ctx, c, e.url("/big"), len(e.bigBody)); err != nil {
		t.Fatalf("fetch /big: %v", err)
	}
	targetHost, _, _ := net.SplitHostPort(e.webAddr)
	byIP := e.waitDestination(t, "by IP", func(d api.DestinationTraffic) bool {
		return d.Host == targetHost && d.Down >= uint64(len(e.bigBody)) && d.Active == 0
	})
	if byIP.Kind != api.DestinationKindIP || byIP.Up == 0 || byIP.Connections < 1 || byIP.Failed != 0 {
		t.Errorf("IP entry = %+v", byIP)
	}
	if byIP.Route == "" || byIP.FirstSeen < start || byIP.LastSeen < byIP.FirstSeen {
		t.Errorf("IP entry route/times = %q %d %d (start %d)", byIP.Route, byIP.FirstSeen, byIP.LastSeen, start)
	}
	if len(byIP.Ports) != 1 {
		t.Errorf("IP entry ports = %v, want the one target port", byIP.Ports)
	}

	// 2. Same target, HTTP Host example.com: the sniffer names the
	// destination, the IP stays alongside.
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, e.url("/small"), nil)
	req.Host = "example.com"
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("fetch with Host: %v", err)
	}
	resp.Body.Close()
	sniffed := e.waitDestination(t, "sniffed Host", func(d api.DestinationTraffic) bool {
		return d.Host == "example.com" && d.Down > 0
	})
	if sniffed.Kind != api.DestinationKindDomain || sniffed.IP != targetHost {
		t.Errorf("sniffed entry = %+v, want kind domain with ip %s", sniffed, targetHost)
	}
	if sniffed.App != byIP.App {
		t.Errorf("same client process landed in two apps: %q vs %q", sniffed.App, byIP.App)
	}

	// 3. A port nothing listens on: the connection closes without a reply.
	closed := stressFreePort(t)
	closedAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(closed))
	if err := fetch(ctx, c, "http://"+closedAddr+"/", -1); err == nil {
		t.Fatal("fetch to a closed port succeeded")
	}
	failed := e.waitDestination(t, "failed", func(d api.DestinationTraffic) bool {
		return d.Host == "127.0.0.1" && containsPort(d.Ports, uint16(closed)) && d.Failed > 0
	})
	t.Logf("failed entry: %+v", failed)

	// The app filter returns that app's entries only; an unknown app none.
	app := byIP.App
	for _, d := range e.destinations(&app, nil) {
		if d.App != app {
			t.Errorf("app filter leaked %q", d.App)
		}
	}
	if got := e.destinations(strPtr("/no/such/app"), nil); len(got) != 0 {
		t.Errorf("unknown app returned %+v", got)
	}
	// since in the future: nothing.
	future := time.Now().Add(time.Hour).UnixMilli()
	if got := e.destinations(nil, &future); len(got) != 0 {
		t.Errorf("since=future returned %+v", got)
	}
	tr.CloseIdleConnections()

	// A new session starts with an empty history.
	e.stop()
	if got := e.destinations(nil, nil); len(got) != 0 {
		t.Errorf("after stop: %+v", got)
	}
	e.activate(nodeNative)
	if got := e.destinations(nil, nil); len(got) != 0 {
		t.Errorf("fresh session inherited history: %+v", got)
	}
}

func containsPort(ports []uint16, p uint16) bool {
	for _, q := range ports {
		if q == p {
			return true
		}
	}
	return false
}

// TestDestinationHistoryStaysInItsVerb guards the privacy rule: the per-app
// destination history leaves the session only through the
// traffic_destinations reply. No other daemon code may read it — so it cannot
// reach a log line, a log download, the persisted store, or a doctor /
// diagnose / network report.
func TestDestinationHistoryStaysInItsVerb(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		n := strings.Count(string(src), "TrafficDestinations(")
		want := 0
		if f == "manager.go" {
			want = 1 // trafficDestinations, the verb handler
		}
		if n != want {
			t.Errorf("%s reads the destination history %d times, want %d", f, n, want)
		}
	}
}
