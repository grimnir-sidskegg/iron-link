package main

import (
	"bytes"
	"reflect"
	"strings"
	"testing"
)

// TestApplyUpdateURLOverride: unset → the production list, silently; a
// list of http(s) URLs → the override, trimmed, with the startup log line;
// any entry that is not an http(s) URL drops the whole override back to
// the production list, with a log line saying so.
func TestApplyUpdateURLOverride(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want []string
		log  string // "" = nothing logged
	}{
		{"unset", "", updateManifestURLs, ""},
		{"blank entries only", " , ", updateManifestURLs, ""},
		{"one http URL", "http://198.51.100.1:8000/update.json",
			[]string{"http://198.51.100.1:8000/update.json"}, "overridden by IRON_LINK_UPDATE_URL"},
		{"list with spaces", " https://update.example.com/update.json , http://127.0.0.1:8000/update.json ,",
			[]string{"https://update.example.com/update.json", "http://127.0.0.1:8000/update.json"},
			"overridden by IRON_LINK_UPDATE_URL"},
		{"file scheme", "file:///tmp/update.json", updateManifestURLs, "override ignored"},
		{"no scheme", "198.51.100.1:8000/update.json", updateManifestURLs, "override ignored"},
		{"no host", "http:///update.json", updateManifestURLs, "override ignored"},
		{"one bad entry rejects all", "https://update.example.com/update.json,ftp://example.com/update.json",
			updateManifestURLs, "override ignored"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := emptyManager(t)
			var logw bytes.Buffer
			teeLogger(t, m, &logw)
			m.applyUpdateURLOverride(func(string) string { return tc.raw })
			if got := m.manifestURLs(); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("manifest URLs = %q, want %q", got, tc.want)
			}
			switch {
			case tc.log == "" && logw.Len() != 0:
				t.Fatalf("unexpected log: %q", logw.String())
			case tc.log != "" && !strings.Contains(logw.String(), tc.log):
				t.Fatalf("log = %q, want it to contain %q", logw.String(), tc.log)
			}
		})
	}
}

// TestParseUpdateSeqFloor: the stamped build floor is a decimal seq; the
// unstamped default and a blank stamp mean no floor; anything else is an
// error (the check is then skipped, not run without the floor).
func TestParseUpdateSeqFloor(t *testing.T) {
	for _, tc := range []struct {
		raw     string
		want    uint64
		wantErr bool
	}{
		{raw: updateSeqFloor, want: 0}, // the unstamped default
		{raw: "", want: 0},
		{raw: " 12 ", want: 12},
		{raw: "18446744073709551615", want: 1<<64 - 1},
		{raw: "-1", wantErr: true},
		{raw: "0x10", wantErr: true},
		{raw: "seven", wantErr: true},
	} {
		got, err := parseUpdateSeqFloor(tc.raw)
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Fatalf("parseUpdateSeqFloor(%q) = %d, %v; want %d, err=%v", tc.raw, got, err, tc.want, tc.wantErr)
		}
	}
}
