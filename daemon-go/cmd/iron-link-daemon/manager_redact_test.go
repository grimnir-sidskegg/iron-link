package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"ironlink/daemon/internal/api"
)

// TestSubscriptionTokenRedacted: a subscription fetch that fails — the
// provider answering 500, or nothing listening — must not leave the URL's
// token in the persisted last_error, the add/refresh replies, or any log
// line (files, history, live events all carry the same text).
func TestSubscriptionTokenRedacted(t *testing.T) {
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer failing.Close()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := l.Addr().String()
	l.Close() // connection refused from here on

	for name, base := range map[string]string{"http-500": failing.URL, "refused": "http://" + closedAddr} {
		t.Run(name, func(t *testing.T) {
			m := subLoopManager(t)
			var tee bytes.Buffer
			teeLogger(t, m, &tee)
			url := base + "/sub/SECRET-TOKEN-123?token=abc"
			subName := "prov"

			var replies []string
			add := m.Handle(api.Request{Command: api.CmdAddSub, URL: &url, Name: &subName})
			if add.Status != api.StatusRefreshed || len(add.Refreshed) != 1 || add.Refreshed[0].Error == "" {
				t.Fatalf("add_subscription = %+v, want a refreshed reply carrying the fetch error", add)
			}
			replies = append(replies, mustJSON(t, add))
			replies = append(replies, mustJSON(t, m.Handle(api.Request{Command: api.CmdRefreshSubs})))

			list := m.Handle(api.Request{Command: api.CmdListSubs})
			if len(list.Subscriptions) != 1 || list.Subscriptions[0].LastError == "" {
				t.Fatalf("list_subscriptions = %+v, want the stored last_error", list)
			}
			lastErr := list.Subscriptions[0].LastError
			if name == "refused" && !strings.Contains(lastErr, "http://127.0.0.1:") {
				t.Errorf("last_error %q lost the host (it should still say which provider failed)", lastErr)
			}

			var history []string
			for _, e := range m.log.History(1000) {
				history = append(history, e.Message)
			}
			for what, text := range map[string]string{
				"last_error": lastErr,
				"replies":    strings.Join(replies, "\n"),
				"log tee":    tee.String(),
				"history":    strings.Join(history, "\n"),
			} {
				for _, secret := range []string{"SECRET-TOKEN-123", "token=abc", "abc"} {
					if strings.Contains(text, secret) {
						t.Errorf("%s leaks %q:\n%s", what, secret, text)
					}
				}
			}
			if !strings.Contains(tee.String(), "initial fetch failed") || !strings.Contains(tee.String(), "manual refresh failed") {
				t.Errorf("the failed fetches were not logged:\n%s", tee.String())
			}
		})
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(fmt.Errorf("marshal: %w", err))
	}
	return string(b)
}
