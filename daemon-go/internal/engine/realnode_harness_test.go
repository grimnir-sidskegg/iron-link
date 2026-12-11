// Shared harness for the real-node tests (realnode_test.go,
// realnode_diagnose_test.go, bridge_udp_test.go, session_test.go).
//
// IRON_LINK_TEST_NODE_URL holds either ONE share link or the path of a
// plain-text file with one link per line (blank lines and lines starting with
// '#' are ignored, like a subscription's link list). It stays an environment
// variable, not a flag: a link carries credentials and a process's argv is
// visible to other users.
//
// Every node becomes a subtest named by its display name (the link fragment),
// so the real-node tests form the matrix TestX/<node>/<core> — one core
// subtest per core eligible for the node, named by api.CoreType ("SingBox",
// "Xray") — or TestX/<node> where the core does not matter. Select with the
// standard -run, e.g. -run 'TestRealNodeDiagnose/my-node/Xray'.
package engine

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"testing"
	"unicode"

	"ironlink/daemon/internal/api"
	ilproxy "ironlink/daemon/internal/proxy"
)

// realNodeEnv names the variable holding the share link or link file.
const realNodeEnv = "IRON_LINK_TEST_NODE_URL"

// TestRealNodeDiagnose extras, passed after -args:
//
//	go test ./internal/engine -run TestRealNodeDiagnose -args -diag.control-sni=a.example.com,b.example.com
var (
	diagControlSNI = flag.String("diag.control-sni", "", "TestRealNodeDiagnose: comma-separated control SNI hostnames for the tls stage")
	diagBulkURL    = flag.String("diag.bulk-url", "", "TestRealNodeDiagnose: override the bulk-download URL")
)

// namedProfile is one real node and its subtest name.
type namedProfile struct {
	Name    string
	Profile ilproxy.Profile
}

// realNodes loads the nodes from IRON_LINK_TEST_NODE_URL: it skips the test
// when the variable is unset and fails it on an unreadable file or an
// unparsable link.
func realNodes(t *testing.T) []namedProfile {
	t.Helper()
	value := strings.TrimSpace(os.Getenv(realNodeEnv))
	if value == "" {
		t.Skipf("set %s to a share link (vless://, hysteria2://, …) or to a file with one link per line to run the real-node tests", realNodeEnv)
	}
	nodes, err := loadRealNodes(value)
	if err != nil {
		t.Fatalf("%s: %v", realNodeEnv, err)
	}
	return nodes
}

// loadRealNodes reads value as a single share link when it has a scheme
// separator, otherwise as the path of a link file.
func loadRealNodes(value string) ([]namedProfile, error) {
	if strings.Contains(value, "://") {
		return parseRealNodes(strings.NewReader(value), "the share link")
	}
	f, err := os.Open(value)
	if err != nil {
		return nil, fmt.Errorf("read the link file: %w", err)
	}
	defer f.Close()
	return parseRealNodes(f, value)
}

// parseRealNodes parses one link per line. Errors name the line, never the
// link: it carries credentials.
func parseRealNodes(r io.Reader, source string) ([]namedProfile, error) {
	var nodes []namedProfile
	seen := map[string]int{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024) // xhttp extras make long links
	for line := 1; sc.Scan(); line++ {
		raw := strings.TrimSpace(sc.Text())
		if raw == "" || strings.HasPrefix(raw, "#") {
			continue
		}
		p, err := ilproxy.ParseURL(raw)
		if err != nil {
			return nil, fmt.Errorf("%s, line %d: unparsable share link: %v", source, line, redactURLError(err))
		}
		name := realNodeName(raw, p)
		if name == "" {
			name = fmt.Sprintf("node%d", len(nodes)+1)
		}
		seen[name]++
		if n := seen[name]; n > 1 {
			name = fmt.Sprintf("%s-%d", name, n)
		}
		nodes = append(nodes, namedProfile{Name: name, Profile: p})
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read %s: %w", source, err)
	}
	if len(nodes) == 0 {
		return nil, fmt.Errorf("%s holds no share links", source)
	}
	return nodes, nil
}

// redactURLError drops the *url.Error wrapper, whose message repeats the whole
// link.
func redactURLError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// realNodeName is the node's display name made usable as a -run element, or
// "" when the link names no node (the parsers then report a generic default
// such as "New Hysteria2"). vmess carries its name inside the payload.
func realNodeName(raw string, p ilproxy.Profile) string {
	u, err := url.Parse(raw)
	if err != nil || (u.Fragment == "" && u.Scheme != "vmess") {
		return ""
	}
	return sanitizeSubtestName(p.DisplayName())
}

// sanitizeSubtestName keeps letters, digits, '-', '_' and '.', and turns every
// other run of characters into one '_': -run splits its pattern on '/' and
// reads each element as a regular expression.
func sanitizeSubtestName(s string) string {
	var b strings.Builder
	pending := false
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_' || r == '.' {
			if pending && b.Len() > 0 {
				b.WriteByte('_')
			}
			pending = false
			b.WriteRune(r)
			continue
		}
		pending = true
	}
	return b.String()
}

// forEachRealNode runs fn as one subtest per node.
func forEachRealNode(t *testing.T, fn func(t *testing.T, p ilproxy.Profile)) {
	t.Helper()
	for _, n := range realNodes(t) {
		t.Run(n.Name, func(t *testing.T) { fn(t, n.Profile) })
	}
}

// forEachRealNodeCore runs fn as one subtest per node and, under it, one per
// core eligible for that node (ilproxy.EligibleCores, the eligible_cores of
// list_nodes).
func forEachRealNodeCore(t *testing.T, fn func(t *testing.T, p ilproxy.Profile, core api.CoreType)) {
	t.Helper()
	forEachRealNode(t, func(t *testing.T, p ilproxy.Profile) {
		cores := ilproxy.EligibleCores(p)
		if len(cores) == 0 {
			t.Fatalf("no core can dial this %s node", p.Kind())
		}
		for _, core := range cores {
			t.Run(string(core), func(t *testing.T) { fn(t, p, core) })
		}
	})
}

// diagControlSNIs splits -diag.control-sni.
func diagControlSNIs() []string {
	var out []string
	for s := range strings.SplitSeq(*diagControlSNI, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// TestParseRealNodes pins the link-file format and the subtest naming.
func TestParseRealNodes(t *testing.T) {
	const uuid = "88f2c0dc-a8e3-49f4-89b9-b3b54f1cad3a"
	file := strings.Join([]string{
		"# lab nodes",
		"",
		"vless://" + uuid + "@203.0.113.1:443?encryption=none&type=tcp#Node%20One",
		"   ",
		"hysteria2://secret@198.51.100.2:443?sni=example.com",
		"vless://" + uuid + "@203.0.113.3:443?encryption=none#Node%20One",
		"trojan://secret@[2001:db8::1]:443?sni=example.com#%F0%9F%87%BA%F0%9F%87%B8%20Miami/edge",
	}, "\n")
	nodes, err := parseRealNodes(strings.NewReader(file), "links.txt")
	if err != nil {
		t.Fatalf("parseRealNodes: %v", err)
	}
	var names []string
	for _, n := range nodes {
		names = append(names, n.Name)
	}
	want := []string{"Node_One", "node2", "Node_One-2", "Miami_edge"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Errorf("names = %q, want %q", names, want)
	}
	if nodes[1].Profile.Kind() != ilproxy.ProtocolHysteria2 {
		t.Errorf("node2 kind = %s, want hysteria2", nodes[1].Profile.Kind())
	}
}

// TestParseRealNodesErrors: a bad line is reported by number without its
// contents, and a file of only comments is an error.
func TestParseRealNodesErrors(t *testing.T) {
	_, err := parseRealNodes(strings.NewReader("# ok\nvless://x@203.0.113.1:443#a\nbogus://topsecret@203.0.113.2:1%zz\n"), "links.txt")
	if err == nil || !strings.Contains(err.Error(), "links.txt, line 3") {
		t.Fatalf("err = %v, want a line-3 error", err)
	}
	if strings.Contains(err.Error(), "topsecret") {
		t.Errorf("error leaks the link: %v", err)
	}
	_, err = parseRealNodes(strings.NewReader("vless://x@203.0.113.1:443#a\nsocks9://topsecret@203.0.113.2:1#b\n"), "links.txt")
	if err == nil || !strings.Contains(err.Error(), "line 2") || strings.Contains(err.Error(), "topsecret") {
		t.Errorf("unsupported scheme: err = %v, want a line-2 error without the link", err)
	}
	if _, err := parseRealNodes(strings.NewReader("# nothing\n\n"), "links.txt"); err == nil {
		t.Error("a file without links must be an error")
	}
}

// TestLoadRealNodesSourceKinds: a value with a scheme is one link, anything
// else is a file path; an unreadable file is an error.
func TestLoadRealNodesSourceKinds(t *testing.T) {
	link := "vless://88f2c0dc-a8e3-49f4-89b9-b3b54f1cad3a@203.0.113.1:443?encryption=none#solo"
	nodes, err := loadRealNodes(link)
	if err != nil || len(nodes) != 1 || nodes[0].Name != "solo" {
		t.Fatalf("single link: %v, %+v", err, nodes)
	}
	path := t.TempDir() + "/links.txt"
	if err := os.WriteFile(path, []byte(link+"\n"+strings.Replace(link, "#solo", "#duo", 1)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	nodes, err = loadRealNodes(path)
	if err != nil || len(nodes) != 2 || nodes[1].Name != "duo" {
		t.Fatalf("link file: %v, %+v", err, nodes)
	}
	if _, err := loadRealNodes(t.TempDir() + "/missing.txt"); err == nil {
		t.Error("a missing file must be an error")
	}
}
