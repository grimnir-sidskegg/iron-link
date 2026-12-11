package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestClockOffset(t *testing.T) {
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	end := start.Add(200 * time.Millisecond)
	// Server time ≈ 90 s behind the device.
	date := start.Add(-90 * time.Second).Truncate(time.Second)
	if got := clockOffset(start, end, date); got != 90*time.Second && got != 89*time.Second {
		t.Fatalf("offset %v, want ~90s", got)
	}
}

func TestProbeClockHosts(t *testing.T) {
	skewed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Date", time.Now().Add(-5*time.Minute).UTC().Format(http.TimeFormat))
	}))
	defer skewed.Close()
	host := strings.TrimPrefix(skewed.URL, "http://")

	r := probeClockHosts(context.Background(), skewed.Client(), "http://", []string{host})
	if r.Err != "" || r.Host != host {
		t.Fatalf("%+v", r)
	}
	if r.Offset < 299*time.Second || r.Offset > 301*time.Second {
		t.Fatalf("offset %v, want ~5m", r.Offset)
	}

	// A dead reference next to a live one: the live one answers.
	r = probeClockHosts(context.Background(), skewed.Client(), "http://", []string{"127.0.0.1:1", host})
	if r.Err != "" || r.Host != host {
		t.Fatalf("%+v", r)
	}
	// All dead: the error names each host.
	r = probeClockHosts(context.Background(), skewed.Client(), "http://", []string{"127.0.0.1:1"})
	if r.Err == "" || !strings.Contains(r.Err, "127.0.0.1:1") {
		t.Fatalf("%+v", r)
	}
}
