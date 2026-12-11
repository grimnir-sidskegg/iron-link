package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ironlink/daemon/internal/api"
)

// TestDiagnosticsSettingsRoundTrip: the diagnostics block is stored and read
// back; a file that predates it (or nulls it) yields the default empty block,
// emitted as a list, never null.
func TestDiagnosticsSettingsRoundTrip(t *testing.T) {
	s := settingsStore(t)
	in := DefaultSettings()
	in.Diagnostics = &api.DiagnosticsSettings{
		ControlSNIs: []string{"example.com", "cdn.example.org"},
		BulkURL:     "https://example.com/100k.bin",
	}
	if err := s.SaveSettings(in); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	out, err := s.LoadSettings()
	if err != nil {
		t.Fatalf("LoadSettings: %v", err)
	}
	if out.Diagnostics == nil || strings.Join(out.Diagnostics.ControlSNIs, ",") != "example.com,cdn.example.org" ||
		out.Diagnostics.BulkURL != "https://example.com/100k.bin" {
		t.Fatalf("diagnostics round-trip mismatch: %+v", out.Diagnostics)
	}

	for _, doc := range []string{`{"log_level": "warn"}`, `{"diagnostics": null}`, `{"diagnostics": {}}`} {
		if err := os.WriteFile(filepath.Join(s.Dir(), "settings.json"), []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := s.LoadSettings()
		if err != nil {
			t.Fatalf("%s: LoadSettings: %v", doc, err)
		}
		if got.Diagnostics == nil || got.Diagnostics.ControlSNIs == nil || len(got.Diagnostics.ControlSNIs) != 0 || got.Diagnostics.BulkURL != "" {
			t.Fatalf("%s: want the default diagnostics block, got %+v", doc, got.Diagnostics)
		}
		raw, _ := json.Marshal(got)
		if !strings.Contains(string(raw), `"diagnostics":{"control_snis":[],"bulk_url":""}`) {
			t.Fatalf("%s: emitted %s", doc, raw)
		}
	}
}

func TestValidateDiagnosticsSettings(t *testing.T) {
	bad := []api.DiagnosticsSettings{
		{ControlSNIs: []string{""}},
		{ControlSNIs: []string{"198.51.100.7"}},
		{ControlSNIs: []string{"https://example.com"}},
		{ControlSNIs: []string{"exa mple.com"}},
		{ControlSNIs: []string{"a", "b", "c", "d", "e", "f", "g", "h", "i"}},
		{BulkURL: "ftp://example.com/file"},
		{BulkURL: "example.com/file"},
	}
	for _, d := range bad {
		s := DefaultSettings()
		s.Diagnostics = &d
		if err := ValidateSettings(s); err == nil {
			t.Errorf("%+v: want a validation error", d)
		}
	}
	s := DefaultSettings()
	s.Diagnostics = &api.DiagnosticsSettings{ControlSNIs: []string{"example.com", "www.example.org"}, BulkURL: "http://example.com/x"}
	if err := ValidateSettings(s); err != nil {
		t.Fatalf("valid diagnostics rejected: %v", err)
	}
	s.Diagnostics = nil // a Go caller without the block
	if err := ValidateSettings(s); err != nil {
		t.Fatalf("nil diagnostics rejected: %v", err)
	}
}
