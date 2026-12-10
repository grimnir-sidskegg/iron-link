package store

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// FuzzLoadSaveProfile: whatever profile file LoadProfile accepts, saving it
// and loading the result is idempotent — the second save writes exactly the
// bytes of the first.
func FuzzLoadSaveProfile(f *testing.F) {
	f.Add([]byte(fixtureProfile))
	f.Add([]byte(`{"schema_version":3,"name":"main","active_node_id":null,"subscriptions":[],"nodes":[` +
		`{"id":"g1","sub_id":"sub-1","profile":null,"group":{"name":"Auto","all_of_sub":"sub-1","probe":{}},"preferences":{"core_override":null}}],` +
		`"routing_configs":[],"active_routing_id":null}`))
	f.Add([]byte(`{"schema_version":2,"name":"main","subscriptions":[{"id":"s","name":"S","url":"https://example.com/sub","last_updated":"2026-06-09T07:18:45Z","update_interval_sec":86400,"enabled":true}],"nodes":[]}`))
	f.Add([]byte(strings.Replace(fixtureProfile, `"sub_id": null,`, `"sub_id": null, "group": null,`, 1)))
	f.Fuzz(func(t *testing.T, raw []byte) {
		dir := t.TempDir()
		path := filepath.Join(dir, "profiles", "main.json")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		s := OpenAt(dir)
		p, err := s.LoadProfile("main")
		if err != nil {
			return
		}
		if err := s.SaveProfile("main", p); err != nil {
			return // e.g. an unencodable raw block — nothing was written
		}
		first, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		p2, err := s.LoadProfile("main")
		if err != nil {
			t.Fatalf("reload of a saved profile failed: %v\n%s", err, first)
		}
		if err := s.SaveProfile("main", p2); err != nil {
			t.Fatalf("re-save failed: %v", err)
		}
		second, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(first, second) {
			t.Fatalf("load/save is not idempotent:\n first: %s\nsecond: %s", first, second)
		}
	})
}
