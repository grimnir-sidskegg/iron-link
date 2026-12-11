package subscription

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ironlink/daemon/internal/api"
	"ironlink/daemon/internal/proxy"
	"ironlink/daemon/internal/store"
)

const (
	linkA = "vless://88f2c0dc-a8e3-49f4-89b9-b3b54f1cad3a@203.0.113.1:443?security=reality&sni=g.com&fp=chrome&pbk=PBK&sid=01ab&type=xhttp&mode=auto#node-a"
	linkB = "vless://99f2c0dc-a8e3-49f4-89b9-b3b54f1cad3a@203.0.113.2:443#node-b"
)

// TestNodeKeyGroupVsProxy: nodeKey never dereferences a group's nil profile,
// keys a group by name under a synthetic "group" kind that cannot collide with
// any real proxy key, and gives two same-named groups the same key (so a
// provider group survives a refresh by name).
func TestNodeKeyGroupVsProxy(t *testing.T) {
	proxyNode, _ := proxy.ParseURL(linkA)
	pn := store.NewNode(proxyNode.(*proxy.VlessConfig), nil)
	g1 := store.NewGroupNode(store.GroupSpec{Name: "Auto"}, nil)
	g2 := store.NewGroupNode(store.GroupSpec{Name: "Auto"}, nil) // different UUID, same name
	g3 := store.NewGroupNode(store.GroupSpec{Name: "Other"}, nil)

	if nodeKey(&g1) != nodeKey(&g2) {
		t.Error("two groups with the same name must share a key (name-stable across refresh)")
	}
	if nodeKey(&g1) == nodeKey(&g3) {
		t.Error("groups with different names must differ")
	}
	if nodeKey(&g1) == nodeKey(&pn) {
		t.Error("a group key must never collide with a proxy key")
	}
}

func TestParsePlainAndGarbage(t *testing.T) {
	body := linkA + "\n# comment\nssr://nope@h:443\n\n" + linkB + "\n"
	o, err := Parse(body, "sub-1", FormatAuto)
	if err != nil {
		t.Fatal(err)
	}
	if o.Format != FormatLinks {
		t.Errorf("format = %s, want links", o.Format)
	}
	if len(o.Nodes) != 2 {
		t.Fatalf("nodes = %d, want 2 (garbage skipped)", len(o.Nodes))
	}
	// The comment/blank lines are not entries; the ssr:// line is an entry we
	// could not express, and the report says so.
	if o.Entries != 3 || o.Unrecognized != 1 || o.Duplicates != 0 {
		t.Errorf("accounting = %d entries / %d unrecognized / %d duplicates, want 3/1/0",
			o.Entries, o.Unrecognized, o.Duplicates)
	}
	if o.Nodes[0].DisplayName() != "node-a" || o.Nodes[1].DisplayName() != "node-b" {
		t.Errorf("names: %q, %q", o.Nodes[0].DisplayName(), o.Nodes[1].DisplayName())
	}
	if o.Nodes[0].SubID == nil || *o.Nodes[0].SubID != "sub-1" {
		t.Errorf("sub id not attached: %v", o.Nodes[0].SubID)
	}
}

// TestParseSkipsUnsupportedTransport: a share link whose type= names a
// transport the parser does not support is skipped as unrecognized, never
// imported as a TCP node, and the remaining lines still import. Missing or
// empty type= keeps meaning TCP.
func TestParseSkipsUnsupportedTransport(t *testing.T) {
	bad := []string{
		"vless://99f2c0dc-a8e3-49f4-89b9-b3b54f1cad3a@198.51.100.10:443?type=httpupgrade&path=%2F#bad-vless-hu",
		"vless://99f2c0dc-a8e3-49f4-89b9-b3b54f1cad3a@198.51.100.11:443?type=no-such-transport#bad-vless-junk",
		"trojan://secret@198.51.100.12:443?security=tls&sni=example.com&type=kcp#bad-trojan-kcp",
	}
	emptyType := "vless://99f2c0dc-a8e3-49f4-89b9-b3b54f1cad3a@198.51.100.13:443?type=#empty-type"
	trojanTCP := "trojan://secret@198.51.100.14:443?security=tls&sni=example.com#trojan-tcp"
	body := strings.Join(append(append([]string{linkA}, bad...), emptyType, trojanTCP, linkB), "\n")

	for _, link := range bad {
		if _, err := proxy.ParseURL(link); err == nil || !strings.Contains(err.Error(), "transport") {
			t.Errorf("%s: err = %v, want an unsupported-transport error", link, err)
		}
	}
	o, err := Parse(body, "s", FormatAuto)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, n := range o.Nodes {
		names = append(names, n.DisplayName())
	}
	want := []string{"node-a", "empty-type", "trojan-tcp", "node-b"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Errorf("imported %v, want %v", names, want)
	}
	if o.Entries != 7 || o.Unrecognized != 3 {
		t.Errorf("accounting = %d entries / %d unrecognized, want 7/3", o.Entries, o.Unrecognized)
	}
}

func TestParseBase64VariantsAndBOM(t *testing.T) {
	plain := linkA + "\n" + linkB
	encodings := map[string]*base64.Encoding{
		"std":    base64.StdEncoding,
		"rawstd": base64.RawStdEncoding,
		"url":    base64.URLEncoding,
		"rawurl": base64.RawURLEncoding,
	}
	for name, enc := range encodings {
		o, err := Parse(enc.EncodeToString([]byte(plain)), "s", FormatAuto)
		if err != nil || len(o.Nodes) != 2 {
			t.Errorf("%s base64 body: %v, nodes = %v", name, err, o)
		}
	}
	// A UTF-8 BOM before the body (or a line) must not hide the links.
	if o, err := Parse("\uFEFF"+plain, "s", FormatAuto); err != nil || len(o.Nodes) != 2 {
		t.Errorf("BOM body: %v, %v", err, o)
	}
	// Valid base64 that decodes to no links, and is no dialect either → error.
	if _, err := Parse("aGVsbG8=", "s", FormatAuto); err == nil {
		t.Error("non-link base64 must be a parse error, not an empty success")
	}
}

// TestParseBase64Whitespace: a base64 body wrapped or indented with any mix
// of \n, \r\n, spaces and tabs still decodes, in every alphabet.
func TestParseBase64Whitespace(t *testing.T) {
	plain := linkA + "\n" + linkB
	wrap := func(s string, n int, sep string) string {
		var b strings.Builder
		for i := 0; i < len(s); i += n {
			b.WriteString(s[i:min(i+n, len(s))])
			b.WriteString(sep)
		}
		return b.String()
	}
	for name, enc := range map[string]*base64.Encoding{
		"std":    base64.StdEncoding,
		"rawstd": base64.RawStdEncoding,
		"url":    base64.URLEncoding,
		"rawurl": base64.RawURLEncoding,
	} {
		encoded := enc.EncodeToString([]byte(plain))
		for sepName, body := range map[string]string{
			"lf76":     wrap(encoded, 76, "\n"),
			"crlf64":   wrap(encoded, 64, "\r\n"),
			"spaces":   "  " + wrap(encoded, 40, " \n  "),
			"tabs":     "\t" + wrap(encoded, 50, "\t\n"),
			"trailing": encoded + "\n\n \t\n",
		} {
			o, err := Parse(body, "s", FormatAuto)
			if err != nil || len(o.Nodes) != 2 || o.Format != FormatLinks {
				t.Errorf("%s/%s: err=%v outcome=%+v", name, sepName, err, o)
			}
		}
	}
}

// TestParsePlainNotMisdecoded: plain bodies stay plain. A plain link list is
// not base64 (':' is outside every alphabet); a plain body made only of
// base64-alphabet characters decodes to bytes without a link and therefore
// is not taken as base64 either.
func TestParsePlainNotMisdecoded(t *testing.T) {
	o, err := Parse(linkA+"\n"+linkB+"\n", "s", FormatAuto)
	if err != nil || len(o.Nodes) != 2 {
		t.Fatalf("plain list: %v, %+v", err, o)
	}
	if o.Nodes[0].DisplayName() != "node-a" {
		t.Errorf("plain list misread: first node %q", o.Nodes[0].DisplayName())
	}
	// Alphabet-only text whose whitespace-stripped form ("helloworldabcd") is
	// a valid base64 length: it decodes, but to no link, so it stays plain
	// text — which carries no link either, hence an error, not a bogus node.
	if decoded, ok := decodeBase64Body("hello world\nabcd\n"); ok {
		t.Errorf("alphabet-only plain text taken as base64: %q", decoded)
	}
	if _, err := Parse("hello world\nabcd\n", "s", FormatAuto); err == nil {
		t.Error("alphabet-only plain text must not yield nodes")
	}
	// Whitespace-only body is not base64 of anything.
	if _, ok := decodeBase64Body(" \n\t\r\n"); ok {
		t.Error("whitespace-only body must not decode")
	}
}

func TestParseDedupsByIdentity(t *testing.T) {
	// The same (protocol, uuid, endpoint) under two names is one node.
	body := linkA + "\n" + strings.Replace(linkA, "#node-a", "#node-a-again", 1)
	o, err := Parse(body, "s", FormatAuto)
	if err != nil {
		t.Fatal(err)
	}
	if len(o.Nodes) != 1 || o.Duplicates != 1 || o.Entries != 2 {
		t.Errorf("dedup: nodes=%d duplicates=%d entries=%d, want 1/1/2",
			len(o.Nodes), o.Duplicates, o.Entries)
	}
}

func TestParseForcedFormatMismatch(t *testing.T) {
	// A links body under a forced non-links format is an honest error, never a
	// silent fall-through to another parser.
	if _, err := Parse(linkA, "s", FormatSIP008); err == nil {
		t.Error("forced format on a mismatched body must error")
	}
}

func TestParseFormatValues(t *testing.T) {
	if f, err := ParseFormat(""); err != nil || f != FormatAuto {
		t.Errorf(`ParseFormat("") = %v, %v — want auto (pre-format stores)`, f, err)
	}
	if _, err := ParseFormat("surge"); err == nil {
		t.Error("unknown format value must be rejected")
	}
}

func TestFetchHeadersAndErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") != "v2rayN/6.23" {
			t.Errorf("UA = %q", r.Header.Get("User-Agent"))
		}
		fmt.Fprint(w, "BODY")
	}))
	defer srv.Close()

	body, err := Fetch(context.Background(), srv.URL, false, "")
	if err != nil || body != "BODY" {
		t.Errorf("Fetch = %q, %v", body, err)
	}

	if _, err := Fetch(context.Background(), "ftp://x", false, ""); err == nil {
		t.Error("non-http scheme must be rejected")
	}

	srv404 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusNotFound)
	}))
	defer srv404.Close()
	if _, err := Fetch(context.Background(), srv404.URL, false, ""); err == nil {
		t.Error("HTTP 404 must be an error")
	}
}

// TestFetchBodyCap: the subscription server is untrusted, so the body is read
// through a cap — one byte over it is an error (with no URL in the message),
// a body exactly at the cap still loads.
func TestFetchBodyCap(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		size := maxSubscriptionSize
		if strings.HasSuffix(r.URL.Path, "/over") {
			size++
		}
		_, _ = w.Write(bytes.Repeat([]byte("x"), size))
	}))
	defer srv.Close()

	_, err := Fetch(context.Background(), srv.URL+"/api/sub/secret-token/over", false, "")
	if err == nil || !strings.Contains(err.Error(), "cap") {
		t.Fatalf("over-cap body: err = %v, want the size-cap error", err)
	}
	if strings.Contains(err.Error(), "secret-token") {
		t.Fatalf("size-cap error leaks the URL: %v", err)
	}

	body, err := Fetch(context.Background(), srv.URL+"/api/sub/secret-token/at", false, "")
	if err != nil || len(body) != maxSubscriptionSize {
		t.Fatalf("at-cap body: len = %d, err = %v", len(body), err)
	}
}

func TestFetchInvalidCertOptIn(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "TLSBODY")
	}))
	defer srv.Close()

	if _, err := Fetch(context.Background(), srv.URL, false, ""); err == nil {
		t.Error("self-signed cert must fail with verification on")
	}
	body, err := Fetch(context.Background(), srv.URL, true, "")
	if err != nil || body != "TLSBODY" {
		t.Errorf("allow_invalid_certs fetch = %q, %v", body, err)
	}
}

// refreshFixture: a profile with one enabled subscription pointing at srvURL,
// one disabled subscription, and existing sub nodes (one with a core
// override) plus a manual node.
func refreshFixture(t *testing.T, srvURL string) (*store.Profile, string) {
	t.Helper()
	p := store.NewProfile("t")
	sub := store.NewSubscription(srvURL, "live")
	subID, err := p.AddSubscription(sub)
	if err != nil {
		t.Fatal(err)
	}
	disabled := store.NewSubscription("http://127.0.0.1:1/unused", "off")
	disabled.Enabled = false
	if _, err := p.AddSubscription(disabled); err != nil {
		t.Fatal(err)
	}

	manual, _ := proxy.ParseURL(linkB)
	p.AddNode(store.NewNode(manual.(*proxy.VlessConfig), nil))

	// Existing subscription node matching linkA's (uuid, address, port), with
	// a pinned core — the override must survive the refresh.
	old, _ := proxy.ParseURL(strings.Replace(linkA, "#node-a", "#old-name", 1))
	oldNode := store.NewNode(old.(*proxy.VlessConfig), &subID)
	pin := api.CoreXray
	oldNode.Preferences.CoreOverride = &pin
	p.Nodes = append(p.Nodes, oldNode)
	return p, subID
}

func TestRefreshCarriesPrefsAndSkipsDisabled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, linkA+"\n"+strings.Replace(linkB, "#node-b", "#sub-b", 1))
	}))
	defer srv.Close()

	p, subID := refreshFixture(t, srv.URL)
	before := time.Now().UTC().Add(-time.Minute)
	p.Subscriptions[0].LastUpdated = before

	results := Refresh(context.Background(), p, "", "")
	if len(results) != 2 {
		t.Fatalf("results = %+v", results)
	}
	if results[0].Err != "" || results[0].Count != 2 {
		t.Errorf("live sub result = %+v", results[0])
	}
	if !results[1].Skipped {
		t.Errorf("disabled sub must be skipped in a sweep: %+v", results[1])
	}

	// 1 manual + 2 fresh sub nodes; the old sub node replaced.
	if len(p.Nodes) != 3 {
		t.Fatalf("nodes = %d, want 3", len(p.Nodes))
	}
	if p.FindNodeByName("old-name") != nil {
		t.Error("stale subscription node must be gone")
	}
	refreshed := p.FindNodeByName("node-a")
	if refreshed == nil || refreshed.SubID == nil || *refreshed.SubID != subID {
		t.Fatalf("refreshed node wrong: %+v", refreshed)
	}
	if refreshed.Preferences.CoreOverride == nil || *refreshed.Preferences.CoreOverride != api.CoreXray {
		t.Error("core override must survive the refresh (uuid+address+port match)")
	}
	if fresh := p.FindNodeByName("sub-b"); fresh == nil || fresh.Preferences.CoreOverride != nil {
		t.Error("a node without a saved pref must stay on auto")
	}
	if !p.Subscriptions[0].LastUpdated.After(before) {
		t.Error("successful refresh must touch last_updated")
	}
}

func TestRefreshFailureKeepsOldNodes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	p, _ := refreshFixture(t, srv.URL)
	stamp := p.Subscriptions[0].LastUpdated

	results := Refresh(context.Background(), p, "", "")
	if results[0].Err == "" {
		t.Fatal("fetch failure must be reported")
	}
	if p.FindNodeByName("old-name") == nil {
		t.Error("failed refresh must keep the old nodes")
	}
	if !p.Subscriptions[0].LastUpdated.Equal(stamp) {
		t.Error("failed refresh must not touch last_updated")
	}
}

func TestRefreshZeroNodesIsFailure(t *testing.T) {
	// An HTTP 200 whose body parses to zero nodes (a captive portal, an HTML
	// error page, a dialect we don't speak) must behave exactly like a fetch
	// failure: error reported, old nodes kept, last_updated untouched.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "<html><body>Please sign in</body></html>")
	}))
	defer srv.Close()

	p, _ := refreshFixture(t, srv.URL)
	stamp := p.Subscriptions[0].LastUpdated

	results := Refresh(context.Background(), p, "", "")
	if results[0].Err == "" {
		t.Fatal("zero-node parse must be reported as an error")
	}
	if p.FindNodeByName("old-name") == nil {
		t.Error("zero-node refresh must keep the old nodes")
	}
	if !p.Subscriptions[0].LastUpdated.Equal(stamp) {
		t.Error("zero-node refresh must not touch last_updated")
	}
}

// TestRefreshPreservesUUIDAndActiveNode is the stable-UUID reconcile: a no-op
// refresh (the server returns the SAME endpoints) keeps every node's UUID, so
// active_node_id stays valid and never resets to nodes[0]. The pre-fix
// delete+re-add minted fresh uuids, dangling active_node_id.
func TestRefreshPreservesUUIDAndActiveNode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, linkA+"\n"+linkB)
	}))
	defer srv.Close()

	p := store.NewProfile("t")
	subID, err := p.AddSubscription(store.NewSubscription(srv.URL, "live"))
	if err != nil {
		t.Fatal(err)
	}
	// Two existing subscription nodes matching the two links, but under DIFFERENT
	// display names — reconcile matches by prefsKey (stream+credential+endpoint),
	// not by name, so the UUID still carries.
	a, _ := proxy.ParseURL(strings.Replace(linkA, "#node-a", "#a-old", 1))
	b, _ := proxy.ParseURL(strings.Replace(linkB, "#node-b", "#b-old", 1))
	nodeA := store.NewNode(a.(*proxy.VlessConfig), &subID)
	nodeB := store.NewNode(b.(*proxy.VlessConfig), &subID)
	p.Nodes = append(p.Nodes, nodeA, nodeB)
	// Pin the active node to the SECOND node, so a reset-to-nodes[0] regression
	// would be visible (nodes[0] is nodeA).
	if err := p.SetActiveNode(nodeB.ID); err != nil {
		t.Fatal(err)
	}

	results := Refresh(context.Background(), p, "", "")
	if len(results) != 1 || results[0].Err != "" {
		t.Fatalf("refresh: %+v", results)
	}
	if results[0].Added != 0 || results[0].Removed != 0 {
		t.Errorf("no-op refresh must add/remove nothing: added=%d removed=%d",
			results[0].Added, results[0].Removed)
	}
	if len(p.Nodes) != 2 {
		t.Fatalf("nodes = %d, want 2", len(p.Nodes))
	}
	// active_node_id still points at the SAME node — not cleared, not reset.
	if p.ActiveNodeID == nil || *p.ActiveNodeID != nodeB.ID {
		t.Fatalf("active_node_id = %v, want %s (preserved across refresh)", p.ActiveNodeID, nodeB.ID)
	}
	if p.ActiveNode() == nil {
		t.Fatal("active node must resolve after the refresh")
	}
	// Both original UUIDs survived (matched, not re-minted).
	if p.FindNodeByID(nodeA.ID) == nil || p.FindNodeByID(nodeB.ID) == nil {
		t.Error("both node UUIDs must survive a no-op refresh")
	}
	// The refreshed node also picked up the fresh display name.
	if p.FindNodeByName("node-a") == nil || p.FindNodeByName("node-b") == nil {
		t.Error("refreshed nodes must carry the new display names")
	}
}

// TestRefreshNewAndRemovedNodes: a link present only in the refresh is a NEW
// node with a fresh uuid (nothing to carry); a previously-stored node absent
// from the refresh is dropped.
func TestRefreshNewAndRemovedNodes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, linkA+"\n"+linkB) // linkA survives, linkB is new
	}))
	defer srv.Close()

	p := store.NewProfile("t")
	subID, err := p.AddSubscription(store.NewSubscription(srv.URL, "live"))
	if err != nil {
		t.Fatal(err)
	}
	const linkC = "vless://cccccccc-a8e3-49f4-89b9-b3b54f1cad3a@203.0.113.9:443#gone"
	a, _ := proxy.ParseURL(linkA)
	c, _ := proxy.ParseURL(linkC)
	survivor := store.NewNode(a.(*proxy.VlessConfig), &subID)
	doomed := store.NewNode(c.(*proxy.VlessConfig), &subID)
	p.Nodes = append(p.Nodes, survivor, doomed)

	results := Refresh(context.Background(), p, "", "")
	if len(results) != 1 || results[0].Err != "" {
		t.Fatalf("refresh: %+v", results)
	}
	if results[0].Added != 1 || results[0].Removed != 1 {
		t.Errorf("diff = added %d / removed %d, want 1/1", results[0].Added, results[0].Removed)
	}
	if p.FindNodeByID(survivor.ID) == nil {
		t.Error("the surviving node must keep its uuid")
	}
	if p.FindNodeByID(doomed.ID) != nil {
		t.Error("the removed node must be dropped")
	}
	fresh := p.FindNodeByName("node-b")
	if fresh == nil {
		t.Fatal("the genuinely-new node must be present")
	}
	if fresh.ID == survivor.ID || fresh.ID == doomed.ID {
		t.Errorf("a new node must get a fresh uuid, got %s", fresh.ID)
	}
}

// TestParseDistinguishesTransportAndSecurity locks the over-collapse fix: two
// nodes sharing server:port:credential but differing only in transport — or
// only in security — are DISTINCT (prefsKey now includes the stable stream
// shape), where they used to dedup into one and one was lost.
func TestParseDistinguishesTransportAndSecurity(t *testing.T) {
	// Same endpoint+uuid, transport xhttp vs ws.
	ws := strings.Replace(strings.Replace(linkA, "type=xhttp", "type=ws", 1), "#node-a", "#node-a-ws", 1)
	if o, err := Parse(linkA+"\n"+ws, "s", FormatAuto); err != nil {
		t.Fatal(err)
	} else if len(o.Nodes) != 2 || o.Duplicates != 0 {
		t.Errorf("transport-differing nodes: nodes=%d dups=%d, want 2/0", len(o.Nodes), o.Duplicates)
	}

	// Same endpoint+uuid, security none vs tls.
	tlsLink := "vless://99f2c0dc-a8e3-49f4-89b9-b3b54f1cad3a@203.0.113.2:443?security=tls&sni=b.example.com&fp=chrome#node-b-tls"
	if o, err := Parse(linkB+"\n"+tlsLink, "s", FormatAuto); err != nil {
		t.Fatal(err)
	} else if len(o.Nodes) != 2 || o.Duplicates != 0 {
		t.Errorf("security-differing nodes: nodes=%d dups=%d, want 2/0", len(o.Nodes), o.Duplicates)
	}

	// Control: an identical stream under a different name STILL dedups (the key
	// did not get too strict).
	same := strings.Replace(linkA, "#node-a", "#node-a-copy", 1)
	if o, err := Parse(linkA+"\n"+same, "s", FormatAuto); err != nil {
		t.Fatal(err)
	} else if len(o.Nodes) != 1 || o.Duplicates != 1 {
		t.Errorf("identical stream must still dedup: nodes=%d dups=%d, want 1/1", len(o.Nodes), o.Duplicates)
	}
}

func TestRefreshOnlyTargetsOneEvenDisabled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, linkA)
	}))
	defer srv.Close()

	p := store.NewProfile("t")
	sub := store.NewSubscription(srv.URL, "solo")
	sub.Enabled = false
	if _, err := p.AddSubscription(sub); err != nil {
		t.Fatal(err)
	}

	results := Refresh(context.Background(), p, "solo", "")
	if len(results) != 1 || results[0].Err != "" || results[0].Count != 1 {
		t.Fatalf("explicit refresh of a disabled sub must run: %+v", results)
	}
}
