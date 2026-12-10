package redact

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestURL(t *testing.T) {
	cases := map[string]string{
		"https://example.com/sub/SECRET-TOKEN-123?token=abc": "https://example.com/…",
		"http://127.0.0.1:2096/sub/SECRET":                   "http://127.0.0.1:2096/…",
		"https://user:pass@example.com":                      "https://example.com/…",
		"https://example.com":                                "https://example.com",
		"https://example.com/":                               "https://example.com",
		"https://example.com/#frag":                          "https://example.com/…",
		"vless://00000000-0000-0000-0000-000000000000@198.51.100.7:443?pbk=KEY#name": "vless://198.51.100.7:443/…",
		"not a url": "(redacted URL)",
	}
	for in, want := range cases {
		if got := URL(in); got != want {
			t.Errorf("URL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTextAndErr(t *testing.T) {
	in := `Get "http://127.0.0.1:9/sub/SECRET-TOKEN-123?token=abc": dial tcp 127.0.0.1:9: connect: connection refused`
	want := `Get "http://127.0.0.1:9/…": dial tcp 127.0.0.1:9: connect: connection refused`
	if got := Text(in); got != want {
		t.Fatalf("Text = %q, want %q", got, want)
	}
	if got := Text("see https://example.com/a/b."); got != "see https://example.com/…." {
		t.Fatalf("Text kept punctuation wrong: %q", got)
	}
	err := Err(fmt.Errorf("fetch https://example.com/x?token=abc: %w", context.Canceled))
	if !errors.Is(err, context.Canceled) || err.Error() != "fetch https://example.com/…: context canceled" {
		t.Fatalf("Err = %v", err)
	}
	if Err(nil) != nil {
		t.Fatal("Err(nil) must be nil")
	}
}

// TestTextQuotedURL: a %q-quoted URL (the *url.Error form) is redacted up to
// its closing quote even when it holds spaces or escaped quotes; redacting
// twice changes nothing (values persisted earlier are redacted on read).
func TestTextQuotedURL(t *testing.T) {
	raw := "https://example.com/sub/SECRET TOKEN?token=a\"bc"
	in := fmt.Sprintf("Get %q: dial tcp: lookup example.com: no such host", raw)
	want := `Get "https://example.com/…": dial tcp: lookup example.com: no such host`
	got := Text(in)
	if got != want {
		t.Fatalf("Text = %q, want %q", got, want)
	}
	if Text(got) != got {
		t.Fatalf("Text is not idempotent: %q", Text(got))
	}
}
