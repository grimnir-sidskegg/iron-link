// Excluded from -race builds: the in-process hysteria server trips a data race
// inside xray itself (transport/internet/hysteria/conn.go: udpSessionManager's
// unsynchronized closed flag, written by run() and read by clean() whenever a
// connection ends), which the detector reports as a test failure.

//go:build !race

package engine

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	ilproxy "ironlink/daemon/internal/proxy"
)

// TestXrayHysteriaClientCacheIsPerInstance pins an upstream xray-core
// behaviour the daemon relies on: the hysteria transport's process-global
// client map (transport/internet/hysteria/dialer.go) is keyed by the
// destination AND the outbound's stream config, and a client is force-closed
// once its owning instance stops (a 1 s cleaner tick).
//
// Older xray keyed that map by the server host:port alone, for the life of the
// process. Two things followed: an auth or pin edit on a hysteria2 node took
// effect only after a daemon restart (every new instance reused the first
// client and its credentials), and an ephemeral probe's QUIC connection
// outlived the probe's Instance.Close. An xray bump that brings either back
// must fail here.
//
// Everything runs in this process over loopback: a hysteria2 server (an xray
// instance with a hysteria inbound, a self-signed certificate and a freedom
// outbound) in front of a local HTTP server, probed through ProbeLatency — the
// daemon's own ephemeral-instance path — with share links parsed by
// ilproxy.ParseURL. Each probe must succeed or fail by ITS OWN password and
// pin, never by an earlier probe's.
func TestXrayHysteriaClientCacheIsPerInstance(t *testing.T) {
	const (
		goodAuth = "good-secret"
		badAuth  = "bad-secret"
	)

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer target.Close()

	certPEM, keyPEM, goodPin := selfSignedHy2Cert(t)
	port := freeUDPPort(t)
	server, err := BuildXray(hy2ServerConfig(t, port, goodAuth, certPEM, keyPEM))
	if err != nil {
		t.Fatalf("build hysteria2 server: %v", err)
	}
	defer server.Close()

	baseline, countable := processUDPSockets(t)

	// A different certificate's pin, in the colon-separated upper-case form
	// panels emit (the daemon strips the colons).
	_, _, otherPin := selfSignedHy2Cert(t)
	badPin := colonHex(otherPin)

	link := func(auth, pin string) string {
		return fmt.Sprintf("hysteria2://%s@127.0.0.1:%d?sni=example.com&pinSHA256=%s#cache-test", auth, port, pin)
	}
	type probe struct {
		auth, pin string
		ok        bool
	}
	good := probe{goodAuth, goodPin, true}
	bad := probe{badAuth, goodPin, false}
	wrongPin := probe{goodAuth, badPin, false}

	sequences := []struct {
		name   string
		probes []probe
	}{
		{"auth good-bad-good", []probe{good, bad, good}},
		{"auth bad-good-bad", []probe{bad, good, bad}},
		{"pin right-wrong-right", []probe{good, wrongPin, good}},
		{"pin wrong-right-wrong", []probe{wrongPin, good, wrongPin}},
	}
	n := 0
	for _, seq := range sequences {
		for i, pr := range seq.probes {
			n++
			p, err := ilproxy.ParseURL(link(pr.auth, pr.pin))
			if err != nil {
				t.Fatalf("%s #%d: parse link: %v", seq.name, i, err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			_, err = ProbeLatency(ctx, p, fmt.Sprintf("hy2-cache-%d", n), target.URL)
			cancel()
			switch {
			case pr.ok && err != nil:
				t.Errorf("%s #%d (auth %q, pin %s): probe failed, want success: %v", seq.name, i, pr.auth, pr.pin, err)
			case !pr.ok && err == nil:
				t.Errorf("%s #%d (auth %q, pin %s): probe succeeded, want failure — a cached client from an earlier probe answered", seq.name, i, pr.auth, pr.pin)
			case !pr.ok:
				t.Logf("%s #%d: failed as expected: %v", seq.name, i, err)
			}
		}
	}

	if !countable {
		t.Log("no /proc socket table on this OS: skipping the leaked-socket check")
		return
	}
	// One more probe, held open, shows the count does see a live client's
	// socket — so the drop back to the baseline below means something.
	p, err := ilproxy.ParseURL(link(goodAuth, goodPin))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := CompileXrayClient(p, "@il-probe-hy2-cache-live")
	if err != nil {
		t.Fatal(err)
	}
	live, err := BuildXray(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	_, err = probeThroughXray(ctx, live, target.URL)
	cancel()
	if err != nil {
		live.Close()
		t.Fatalf("held-open probe: %v", err)
	}
	if during, _ := processUDPSockets(t); during <= baseline {
		live.Close()
		t.Fatalf("%d UDP sockets with a live hysteria client, want more than the %d before the first probe: the socket count does not see the client", during, baseline)
	}
	live.Close()

	// Every probe instance is closed. Within a few cleaner ticks the process
	// must hold no UDP socket beyond those it had before the first probe (the
	// server's listener among them). Two mechanisms close a hysteria client's
	// socket — xray's cleaner and the daemon's own per-instance socket tracker
	// (xray_conns.go) — so this fails only when both regress; the password and
	// pin sequences above are what catch an xray-side cache regression alone.
	deadline := time.Now().Add(5 * time.Second)
	for {
		now, _ := processUDPSockets(t)
		if now <= baseline {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("process holds %d UDP sockets after every probe closed, want <= %d (before the first probe): a hysteria client outlived its instance", now, baseline)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// hy2ServerConfig is a loopback hysteria2 server: one client auth, TLS with
// the given certificate, everything sent to freedom (loopback allowed).
func hy2ServerConfig(t *testing.T, port int, auth, certPEM, keyPEM string) []byte {
	t.Helper()
	cfg, err := json.Marshal(map[string]any{
		"log": map[string]any{"loglevel": "none"},
		"inbounds": []any{map[string]any{
			"listen":   "127.0.0.1",
			"port":     port,
			"protocol": "hysteria",
			"settings": map[string]any{
				"version": 2,
				"clients": []any{map[string]any{"auth": auth}},
			},
			"streamSettings": map[string]any{
				"network":  "hysteria",
				"security": "tls",
				"tlsSettings": map[string]any{
					"certificates": []any{map[string]any{
						"certificate": strings.Split(strings.TrimSpace(certPEM), "\n"),
						"key":         strings.Split(strings.TrimSpace(keyPEM), "\n"),
					}},
				},
				"hysteriaSettings": map[string]any{"version": 2},
			},
		}},
		// Freedom behind a hysteria inbound blocks private destinations by
		// default; the probe target is on loopback.
		"outbounds": []any{map[string]any{
			"protocol": "freedom",
			"settings": map[string]any{"finalRules": []any{
				map[string]any{"action": "allow", "ip": []any{"127.0.0.1/32"}},
			}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// selfSignedHy2Cert returns a fresh ECDSA self-signed certificate and key
// (PEM) and the lower-case hex SHA-256 of the certificate's DER — the value
// a hysteria2 link's pinSHA256 carries.
func selfSignedHy2Cert(t *testing.T) (certPEM, keyPEM, pin string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: "example.com"},
		DNSNames:     []string{"example.com"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(der)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})),
		hex.EncodeToString(sum[:])
}

// colonHex renders a hex string as colon-separated upper-case byte pairs.
func colonHex(h string) string {
	h = strings.ToUpper(h)
	pairs := make([]string, 0, len(h)/2)
	for i := 0; i+1 < len(h); i += 2 {
		pairs = append(pairs, h[i:i+2])
	}
	return strings.Join(pairs, ":")
}

// freeUDPPort returns a loopback UDP port that was free a moment ago.
func freeUDPPort(t *testing.T) int {
	t.Helper()
	c, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).Port
}

// processUDPSockets counts this process's open UDP sockets: the socket
// inodes behind /proc/self/fd that appear in the UDP tables. ok is false
// where there is no /proc socket table (not Linux).
func processUDPSockets(t *testing.T) (n int, ok bool) {
	t.Helper()
	if runtime.GOOS != "linux" {
		return 0, false
	}
	udp := map[string]bool{}
	for _, table := range []string{"/proc/self/net/udp", "/proc/self/net/udp6"} {
		f, err := os.Open(table)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Scan() // header
		for sc.Scan() {
			// sl local rem st tx:rx tr:when retrnsmt uid timeout inode ...
			if fields := strings.Fields(sc.Text()); len(fields) > 9 {
				udp[fields[9]] = true
			}
		}
		f.Close()
	}
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatalf("list /proc/self/fd: %v", err)
	}
	for _, fd := range fds {
		dst, err := os.Readlink(filepath.Join("/proc/self/fd", fd.Name()))
		if err != nil || !strings.HasPrefix(dst, "socket:[") {
			continue
		}
		if udp[strings.TrimSuffix(strings.TrimPrefix(dst, "socket:["), "]")] {
			n++
		}
	}
	return n, true
}
