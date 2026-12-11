package update

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"aead.dev/minisign"
)

// testNow is the fixed check clock: well inside the fixture manifest's
// published_at..expires_at window.
var testNow = time.Date(2026, 8, 27, 12, 0, 0, 0, time.UTC)

type memSeqStore struct {
	seq     uint64
	sets    []uint64
	revoked []uint64
	loadErr error
	saveErr error
}

func (s *memSeqStore) LastSeenSeq() (uint64, error) { return s.seq, s.loadErr }

func (s *memSeqStore) SetLastSeenSeq(seq uint64) error {
	if s.saveErr != nil {
		return s.saveErr
	}
	s.seq = seq
	s.sets = append(s.sets, seq)
	return nil
}

func (s *memSeqStore) RevokedKeyIDs() ([]uint64, error) { return s.revoked, s.loadErr }

func (s *memSeqStore) RevokeKeyID(id uint64) error {
	if s.saveErr != nil {
		return s.saveErr
	}
	s.revoked = append(s.revoked, id)
	return nil
}

// runtimeInstallerArtifact is a downloadable entry matching the platform
// the test runs on.
func runtimeInstallerArtifact() map[string]any {
	return map[string]any{
		"os":     runtime.GOOS,
		"arch":   runtime.GOARCH,
		"kind":   "installer",
		"name":   "iron-link-1.2.3-setup.exe",
		"size":   12345678,
		"sha256": strings.Repeat("ab", 32),
		"urls":   []any{"https://example.com/iron-link-1.2.3-setup.exe"},
	}
}

// checkManifestDoc is validManifestDoc with the artifact list keyed to the
// running platform, so the selection policy is exercised for real.
func checkManifestDoc() map[string]any {
	doc := validManifestDoc()
	doc["artifacts"] = []any{runtimeInstallerArtifact()}
	return doc
}

// signDoc signs the doc the way the publish path does, with the trusted
// comment mirroring the doc's own version/seq.
func signDoc(t *testing.T, key minisign.PrivateKey, doc map[string]any) (data, sig []byte) {
	t.Helper()
	data = marshalDoc(t, doc)
	comment := fmt.Sprintf("version=%v seq=%v", doc["version"], doc["seq"])
	return data, signPrehashed(t, key, data, comment)
}

// serveManifest serves the pair at <base>/update.json(.minisig).
func serveManifest(t *testing.T, manifest, sig []byte) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/update.json", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(manifest)
	})
	mux.HandleFunc("/update.json.minisig", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(sig)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func checkConfig(srv *httptest.Server, store *memSeqStore, keys []trustedKey, current string) Config {
	return Config{
		CurrentVersion: current,
		ManifestURLs:   []string{srv.URL + "/update.json"},
		Transport:      http.DefaultTransport,
		SeqStore:       store,
		Now:            func() time.Time { return testNow },
		keys:           keys,
	}
}

func TestCheckPolicy(t *testing.T) {
	cases := []struct {
		name          string
		current       string
		lastSeen      uint64
		mutate        func(doc map[string]any)
		wantRollback  bool
		wantAvailable bool
		wantStale     bool
		wantArtifact  bool
		wantSets      []uint64
	}{
		{
			name:          "newer version with platform installer",
			current:       "v1.0.0",
			wantAvailable: true,
			wantArtifact:  true,
			wantSets:      []uint64{7},
		},
		{
			name:     "equal version not available",
			current:  "v1.2.3",
			wantSets: []uint64{7}, // seq still advances: the manifest was seen
		},
		{
			name:     "older manifest than current",
			current:  "v2.0.0",
			wantSets: []uint64{7},
		},
		{
			name:     "dev build checked but never prompted",
			current:  "dev",
			wantSets: []uint64{7},
		},
		{
			// CI stamps untagged (tester) builds v0.0.0-<sha>; comparing
			// that would offer every such build a downgrade to the release.
			name:     "untagged CI build checked but never prompted",
			current:  "v0.0.0-abc1234",
			wantSets: []uint64{7},
		},
		{
			name:          "git-describe tail stripped before compare",
			current:       "v1.0.0.r12.gabc1234",
			wantAvailable: true,
			wantArtifact:  true,
			wantSets:      []uint64{7},
		},
		{
			name:     "git-describe tail of the same version",
			current:  "v1.2.3.r4.gdeadbee",
			wantSets: []uint64{7},
		},
		{
			name:    "non-stable channel is not an update",
			current: "v1.0.0",
			mutate:  func(doc map[string]any) { doc["channel"] = "beta" },
			// early exit: seq not persisted for a foreign channel
		},
		{
			name:         "downgraded seq hard-rejected",
			current:      "v1.0.0",
			lastSeen:     10,
			wantRollback: true,
		},
		{
			name:          "equal seq accepted without a rewrite",
			current:       "v1.0.0",
			lastSeen:      7,
			wantAvailable: true,
			wantArtifact:  true,
		},
		{
			name:      "expired manifest is stale, not available",
			current:   "v1.0.0",
			mutate:    func(doc map[string]any) { doc["expires_at"] = "2026-01-01T00:00:00Z" },
			wantStale: true,
			wantSets:  []uint64{7},
		},
		{
			name:    "missing platform entry means notify-only",
			current: "v1.0.0",
			mutate: func(doc map[string]any) {
				doc["artifacts"] = []any{map[string]any{"os": "plan9", "arch": "mips", "kind": "none"}}
			},
			wantAvailable: true,
			wantSets:      []uint64{7},
		},
		{
			name:    "explicit kind none means notify-only",
			current: "v1.0.0",
			mutate: func(doc map[string]any) {
				doc["artifacts"] = []any{map[string]any{"os": runtime.GOOS, "arch": runtime.GOARCH, "kind": "none"}}
			},
			wantAvailable: true,
			wantSets:      []uint64{7},
		},
		{
			// Download refuses everything but kind=installer, so Check must
			// not attach a pkg artifact either: non-nil Artifact promises a
			// working download.
			name:    "pkg kind collapses to notify-only",
			current: "v1.0.0",
			mutate: func(doc map[string]any) {
				a := runtimeInstallerArtifact()
				a["kind"] = "pkg"
				a["name"] = "iron-link-1.2.3.pkg"
				doc["artifacts"] = []any{a}
			},
			wantAvailable: true,
			wantSets:      []uint64{7},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			current, _, keys := genTestKeys(t)
			doc := checkManifestDoc()
			if tc.mutate != nil {
				tc.mutate(doc)
			}
			manifest, sig := signDoc(t, current, doc)
			srv := serveManifest(t, manifest, sig)
			store := &memSeqStore{seq: tc.lastSeen}

			res, err := Check(context.Background(), checkConfig(srv, store, keys, tc.current))
			if tc.wantRollback {
				if !errors.Is(err, ErrRollback) {
					t.Fatalf("want ErrRollback, got %v", err)
				}
				if len(store.sets) != 0 {
					t.Fatalf("rollback must not persist seq, got sets %v", store.sets)
				}
				return
			}
			if err != nil {
				t.Fatalf("Check: %v", err)
			}
			if res.Available != tc.wantAvailable {
				t.Fatalf("Available = %v, want %v (%+v)", res.Available, tc.wantAvailable, res)
			}
			if res.Stale != tc.wantStale {
				t.Fatalf("Stale = %v, want %v", res.Stale, tc.wantStale)
			}
			if gotArtifact := res.Artifact != nil; gotArtifact != tc.wantArtifact {
				t.Fatalf("Artifact = %v, want present=%v", res.Artifact, tc.wantArtifact)
			}
			if !res.CheckedAt.Equal(testNow) {
				t.Fatalf("CheckedAt = %v, want the injected clock %v", res.CheckedAt, testNow)
			}
			if res.VerifiedKey != KeyCurrent {
				t.Fatalf("VerifiedKey = %q, want %q", res.VerifiedKey, KeyCurrent)
			}
			if fmt.Sprint(store.sets) != fmt.Sprint(tc.wantSets) {
				t.Fatalf("seq sets = %v, want %v", store.sets, tc.wantSets)
			}
			if len(store.revoked) != 0 {
				t.Fatalf("a current-signed manifest must not revoke anything, got %v", store.revoked)
			}
		})
	}
}

// TestCheckRecoveryKeyRevokesCurrent pins the revocation half of the
// two-key design: once a recovery-signed manifest is accepted, the current
// key's id is persisted as revoked and every later current-signed manifest
// is refused (with the floor untouched), while the recovery key keeps
// working. A recovery-signed manifest below the floor is a rollback like
// any other and revokes nothing.
func TestCheckRecoveryKeyRevokesCurrent(t *testing.T) {
	current, recovery, keys := genTestKeys(t)
	currentID, recoveryID := keys[0].pub.ID(), keys[1].pub.ID()
	signed := func(key minisign.PrivateKey, seq int) *httptest.Server {
		return serveSigned(t, key, seq, keyIDHex(currentID))
	}
	store := &memSeqStore{seq: 7}

	// Replayed recovery-signed manifest below the floor: rollback, no revocation.
	_, err := Check(context.Background(), checkConfig(signed(recovery, 6), store, keys, "v1.0.0"))
	if !errors.Is(err, ErrRollback) {
		t.Fatalf("want ErrRollback for a recovery-signed manifest below the floor, got %v", err)
	}
	if len(store.revoked) != 0 {
		t.Fatalf("a rollback must not revoke, got %v", store.revoked)
	}

	res, err := Check(context.Background(), checkConfig(signed(recovery, 8), store, keys, "v1.0.0"))
	if err != nil {
		t.Fatalf("recovery-signed check: %v", err)
	}
	if res.VerifiedKey != KeyRecovery || !res.Available {
		t.Fatalf("recovery-signed result: %+v", res)
	}
	if fmt.Sprint(store.revoked) != fmt.Sprint([]uint64{currentID}) {
		t.Fatalf("revoked = %X, want the current key %X", store.revoked, currentID)
	}
	if store.seq != 8 {
		t.Fatalf("floor = %d, want 8", store.seq)
	}

	// The old current key cannot outrun the owner with a higher seq.
	res, err = Check(context.Background(), checkConfig(signed(current, 9), store, keys, "v1.0.0"))
	if !errors.Is(err, ErrRevokedKey) {
		t.Fatalf("want ErrRevokedKey for the revoked current key, got %v (%+v)", err, res)
	}
	if store.seq != 8 || len(store.sets) != 1 {
		t.Fatalf("a revoked-key manifest must not move the floor: seq=%d sets=%v", store.seq, store.sets)
	}

	// Recovery keeps working, and re-accepting it revokes nothing new.
	res, err = Check(context.Background(), checkConfig(signed(recovery, 9), store, keys, "v1.0.0"))
	if err != nil || res.VerifiedKey != KeyRecovery {
		t.Fatalf("second recovery-signed check: %+v, %v", res, err)
	}
	if fmt.Sprint(store.revoked) != fmt.Sprint([]uint64{currentID}) || slices.Contains(store.revoked, recoveryID) {
		t.Fatalf("revoked = %X after the second recovery manifest, want only %X", store.revoked, currentID)
	}
}

// keyIDHex renders a key id the way minisign prints it and revoke_key_ids
// carries it.
func keyIDHex(id uint64) string { return fmt.Sprintf("%016X", id) }

// serveSigned serves a check manifest with the given seq and revoke list,
// signed by key.
func serveSigned(t *testing.T, key minisign.PrivateKey, seq int, revoke ...string) *httptest.Server {
	t.Helper()
	doc := checkManifestDoc()
	doc["seq"] = seq
	if len(revoke) > 0 {
		doc["revoke_key_ids"] = revoke
	}
	manifest, sig := signDoc(t, key, doc)
	return serveManifest(t, manifest, sig)
}

// TestCheckRecoveryKeepsRotatedKey: a build that already carries the
// rotated-in current key reads the recovery manifest that moved clients to
// it (it is still published). Whether the floor is unset (fresh install) or
// already at that seq (the build it rotated to re-reads it), the manifest
// lists only the old key, so the build's own current key stays trusted and
// verifies the next routine release.
func TestCheckRecoveryKeepsRotatedKey(t *testing.T) {
	for _, tc := range []struct {
		name  string
		store func(oldID uint64) *memSeqStore
	}{
		{"fresh install", func(uint64) *memSeqStore { return &memSeqStore{} }},
		{"replay at the floor", func(oldID uint64) *memSeqStore { return &memSeqStore{seq: 8, revoked: []uint64{oldID}} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldCurrent, _, _ := genTestKeys(t)
			newCurrent, recovery, keys := genTestKeys(t)
			newID := keys[0].pub.ID()
			store := tc.store(oldCurrent.ID())

			res, err := Check(context.Background(), checkConfig(serveSigned(t, recovery, 8, keyIDHex(oldCurrent.ID())), store, keys, "v1.0.0"))
			if err != nil || res.VerifiedKey != KeyRecovery {
				t.Fatalf("recovery manifest: %+v, %v", res, err)
			}
			if slices.Contains(store.revoked, newID) {
				t.Fatalf("revoked = %X: the build's own current key %X was retired", store.revoked, newID)
			}
			res, err = Check(context.Background(), checkConfig(serveSigned(t, newCurrent, 9), store, keys, "v1.0.0"))
			if err != nil || res.VerifiedKey != KeyCurrent || store.seq != 9 {
				t.Fatalf("current-signed seq 9: %+v, %v (floor %d)", res, err, store.seq)
			}
		})
	}
}

// TestCheckRecoveryRevokesOnlyListed: the signed list is the whole rule — a
// recovery manifest without it, or listing only keys this build does not
// carry, retires nothing; the recovery key is never retired even if listed;
// an equal-seq recovery manifest still retires what it lists.
func TestCheckRecoveryRevokesOnlyListed(t *testing.T) {
	foreign, _, _ := genTestKeys(t)
	_, recovery, keys := genTestKeys(t)
	currentID, recoveryID := keys[0].pub.ID(), keys[1].pub.ID()

	for _, tc := range []struct {
		name   string
		revoke []string
		want   []uint64
	}{
		{"no list", nil, nil},
		{"foreign key only", []string{keyIDHex(foreign.ID())}, nil},
		{"recovery key listed", []string{keyIDHex(recoveryID)}, nil},
		{"lowercase id, listed twice", []string{strings.ToLower(keyIDHex(currentID)), keyIDHex(currentID)}, []uint64{currentID}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &memSeqStore{seq: 8}
			res, err := Check(context.Background(), checkConfig(serveSigned(t, recovery, 8, tc.revoke...), store, keys, "v1.0.0"))
			if err != nil || res.VerifiedKey != KeyRecovery {
				t.Fatalf("recovery manifest: %+v, %v", res, err)
			}
			if fmt.Sprint(store.revoked) != fmt.Sprint(tc.want) {
				t.Fatalf("revoked = %X, want %X", store.revoked, tc.want)
			}
		})
	}
}

// TestCheckCurrentSignedListIgnored: only a recovery signature can retire a
// key; a current-signed manifest carrying revoke_key_ids changes nothing.
func TestCheckCurrentSignedListIgnored(t *testing.T) {
	current, _, keys := genTestKeys(t)
	store := &memSeqStore{}
	res, err := Check(context.Background(), checkConfig(serveSigned(t, current, 8, keyIDHex(keys[0].pub.ID())), store, keys, "v1.0.0"))
	if err != nil || res.VerifiedKey != KeyCurrent {
		t.Fatalf("current-signed manifest: %+v, %v", res, err)
	}
	if len(store.revoked) != 0 {
		t.Fatalf("revoked = %X, want none", store.revoked)
	}
}

// TestCheckRevokeListTampered: the list is part of the signed body — editing
// it after signing fails verification and revokes nothing.
func TestCheckRevokeListTampered(t *testing.T) {
	foreign, _, _ := genTestKeys(t)
	_, recovery, keys := genTestKeys(t)
	doc := checkManifestDoc()
	doc["seq"] = 8
	doc["revoke_key_ids"] = []string{keyIDHex(foreign.ID())}
	manifest, sig := signDoc(t, recovery, doc)
	tampered := bytes.Replace(manifest, []byte(keyIDHex(foreign.ID())), []byte(keyIDHex(keys[0].pub.ID())), 1)
	if bytes.Equal(tampered, manifest) {
		t.Fatal("test setup: the list was not found in the manifest body")
	}
	store := &memSeqStore{}
	_, err := Check(context.Background(), checkConfig(serveManifest(t, tampered, sig), store, keys, "v1.0.0"))
	if err == nil || !strings.Contains(err.Error(), "signature verification failed") {
		t.Fatalf("want a signature failure, got %v", err)
	}
	if len(store.revoked) != 0 || len(store.sets) != 0 {
		t.Fatalf("a tampered manifest must change nothing: revoked=%X sets=%v", store.revoked, store.sets)
	}
}

func TestCheckMirrorFallback(t *testing.T) {
	current, _, keys := genTestKeys(t)
	manifest, sig := signDoc(t, current, checkManifestDoc())
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	t.Cleanup(bad.Close)
	good := serveManifest(t, manifest, sig)

	store := &memSeqStore{}
	cfg := checkConfig(good, store, keys, "v1.0.0")
	cfg.ManifestURLs = []string{bad.URL + "/update.json", good.URL + "/update.json"}
	res, err := Check(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Check with a failing first mirror: %v", err)
	}
	if !res.Available {
		t.Fatalf("second mirror must win, got %+v", res)
	}
}

// TestCheckMirrorSignatureFallback pins that a mirror serving update.json
// but not its .minisig is skipped whole: the next mirror serves BOTH
// halves, and the first mirror's (different) manifest is never paired with
// the second mirror's signature — mixing would fail verification here.
func TestCheckMirrorSignatureFallback(t *testing.T) {
	current, _, keys := genTestKeys(t)
	lureDoc := checkManifestDoc()
	lureDoc["version"] = "v9.9.9"
	lure, _ := signDoc(t, current, lureDoc)
	manifest, sig := signDoc(t, current, checkManifestDoc())

	half := http.NewServeMux() // no .minisig route: that GET 404s
	half.HandleFunc("/update.json", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(lure)
	})
	halfSrv := httptest.NewServer(half)
	t.Cleanup(halfSrv.Close)
	good := serveManifest(t, manifest, sig)

	store := &memSeqStore{}
	cfg := checkConfig(good, store, keys, "v1.0.0")
	cfg.ManifestURLs = []string{halfSrv.URL + "/update.json", good.URL + "/update.json"}
	res, err := Check(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Check with a signature-less first mirror: %v", err)
	}
	if !res.Available || res.LatestVersion != "v1.2.3" {
		t.Fatalf("second mirror must win with its own pair, got %+v", res)
	}
}

func TestCheckAllMirrorsFail(t *testing.T) {
	_, _, keys := genTestKeys(t)
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	t.Cleanup(bad.Close)
	store := &memSeqStore{}
	cfg := checkConfig(bad, store, keys, "v1.0.0")
	if _, err := Check(context.Background(), cfg); err == nil {
		t.Fatal("want error when every mirror fails")
	}
	if len(store.sets) != 0 {
		t.Fatalf("fetch failure must not persist seq, got %v", store.sets)
	}
}

// TestCheckBuildSeqFloor pins the compiled-in floor: it refuses an older
// manifest on a fresh install, is inclusive (the manifest published when the
// release was built stays acceptable), yields to a higher persisted floor,
// is never persisted itself, and a manifest it refuses revokes nothing.
func TestCheckBuildSeqFloor(t *testing.T) {
	for _, tc := range []struct {
		name         string
		stored       uint64
		floor        uint64
		seq          int
		wantRollback bool
		wantSets     []uint64
	}{
		{name: "fresh install, seq below floor", floor: 7, seq: 6, wantRollback: true},
		{name: "fresh install, seq equal to floor", floor: 7, seq: 7, wantSets: []uint64{7}},
		{name: "fresh install, seq above floor", floor: 7, seq: 8, wantSets: []uint64{8}},
		{name: "stored floor above build floor wins", stored: 10, floor: 7, seq: 8, wantRollback: true},
		{name: "stored floor above build floor, equal seq", stored: 10, floor: 7, seq: 10},
		{name: "build floor above stored floor wins", stored: 3, floor: 7, seq: 5, wantRollback: true},
		{name: "zero floor disables", seq: 1, wantSets: []uint64{1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, recovery, keys := genTestKeys(t)
			// Recovery-signed with a revoke list: a refused manifest must
			// also leave the revocation state alone.
			srv := serveSigned(t, recovery, tc.seq, keyIDHex(keys[0].pub.ID()))
			store := &memSeqStore{seq: tc.stored}
			cfg := checkConfig(srv, store, keys, "v1.0.0")
			cfg.SeqFloor = tc.floor
			res, err := Check(context.Background(), cfg)
			if tc.wantRollback {
				if !errors.Is(err, ErrRollback) {
					t.Fatalf("want ErrRollback, got %v (%+v)", err, res)
				}
				if len(store.sets) != 0 || len(store.revoked) != 0 {
					t.Fatalf("a refused manifest changed state: sets=%v revoked=%X", store.sets, store.revoked)
				}
				return
			}
			if err != nil || !res.Available {
				t.Fatalf("Check: %+v, %v", res, err)
			}
			if fmt.Sprint(store.sets) != fmt.Sprint(tc.wantSets) {
				t.Fatalf("seq sets = %v, want %v", store.sets, tc.wantSets)
			}
		})
	}
}

// countingServer serves a pair like serveManifest and counts the requests
// it receives.
func countingServer(t *testing.T, manifest, sig []byte) (*httptest.Server, *int) {
	t.Helper()
	var hits int
	mux := http.NewServeMux()
	mux.HandleFunc("/update.json", func(w http.ResponseWriter, _ *http.Request) {
		hits++
		_, _ = w.Write(manifest)
	})
	mux.HandleFunc("/update.json.minisig", func(w http.ResponseWriter, _ *http.Request) {
		hits++
		_, _ = w.Write(sig)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, &hits
}

// signedPair signs a check manifest with the given seq after mutate.
func signedPair(t *testing.T, key minisign.PrivateKey, seq int, mutate func(doc map[string]any)) (manifest, sig []byte) {
	t.Helper()
	doc := checkManifestDoc()
	doc["seq"] = seq
	if mutate != nil {
		mutate(doc)
	}
	return signDoc(t, key, doc)
}

func mirrorConfig(store *memSeqStore, keys []trustedKey, srvs ...*httptest.Server) Config {
	cfg := checkConfig(srvs[0], store, keys, "v1.0.0")
	cfg.ManifestURLs = nil
	for _, s := range srvs {
		cfg.ManifestURLs = append(cfg.ManifestURLs, s.URL+"/update.json")
	}
	return cfg
}

// TestCheckMirrorFallthroughOnRefusedPair: a mirror whose pair fetches fine
// but is refused by verification or a policy gate no longer pins the check —
// the next mirror's valid pair wins, and the refused pair changes no state.
func TestCheckMirrorFallthroughOnRefusedPair(t *testing.T) {
	for _, tc := range []struct {
		name  string
		store func(currentID uint64) *memSeqStore
		bad   func(t *testing.T, current, recovery minisign.PrivateKey) (manifest, sig []byte)
		good  func(t *testing.T, current, recovery minisign.PrivateKey) (manifest, sig []byte)
	}{
		{
			name:  "bad signature",
			store: func(uint64) *memSeqStore { return &memSeqStore{} },
			bad: func(t *testing.T, current, _ minisign.PrivateKey) ([]byte, []byte) {
				m, s := signedPair(t, current, 8, nil)
				m = bytes.Clone(m)
				m[len(m)/2] ^= 0x01
				return m, s
			},
			good: func(t *testing.T, current, _ minisign.PrivateKey) ([]byte, []byte) {
				return signedPair(t, current, 8, nil)
			},
		},
		{
			name:  "rollback seq",
			store: func(uint64) *memSeqStore { return &memSeqStore{seq: 7} },
			bad: func(t *testing.T, current, _ minisign.PrivateKey) ([]byte, []byte) {
				return signedPair(t, current, 5, func(doc map[string]any) { doc["version"] = "v9.9.9" })
			},
			good: func(t *testing.T, current, _ minisign.PrivateKey) ([]byte, []byte) {
				return signedPair(t, current, 8, nil)
			},
		},
		{
			name:  "revoked key",
			store: func(currentID uint64) *memSeqStore { return &memSeqStore{seq: 7, revoked: []uint64{currentID}} },
			bad: func(t *testing.T, current, _ minisign.PrivateKey) ([]byte, []byte) {
				return signedPair(t, current, 9, nil)
			},
			good: func(t *testing.T, _, recovery minisign.PrivateKey) ([]byte, []byte) {
				return signedPair(t, recovery, 8, nil)
			},
		},
		{
			name:  "unknown key",
			store: func(uint64) *memSeqStore { return &memSeqStore{} },
			bad: func(t *testing.T, _, _ minisign.PrivateKey) ([]byte, []byte) {
				foreign, _, _ := genTestKeys(t)
				return signedPair(t, foreign, 9, nil)
			},
			good: func(t *testing.T, current, _ minisign.PrivateKey) ([]byte, []byte) {
				return signedPair(t, current, 8, nil)
			},
		},
		{
			// Inconclusive answers are held back while later mirrors run.
			name:  "expired manifest",
			store: func(uint64) *memSeqStore { return &memSeqStore{} },
			bad: func(t *testing.T, current, _ minisign.PrivateKey) ([]byte, []byte) {
				return signedPair(t, current, 7, func(doc map[string]any) { doc["expires_at"] = "2026-01-01T00:00:00Z" })
			},
			good: func(t *testing.T, current, _ minisign.PrivateKey) ([]byte, []byte) {
				return signedPair(t, current, 8, nil)
			},
		},
		{
			name:  "foreign channel",
			store: func(uint64) *memSeqStore { return &memSeqStore{} },
			bad: func(t *testing.T, current, _ minisign.PrivateKey) ([]byte, []byte) {
				return signedPair(t, current, 9, func(doc map[string]any) { doc["channel"] = "beta" })
			},
			good: func(t *testing.T, current, _ minisign.PrivateKey) ([]byte, []byte) {
				return signedPair(t, current, 8, nil)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current, recovery, keys := genTestKeys(t)
			store := tc.store(keys[0].pub.ID())
			bm, bs := tc.bad(t, current, recovery)
			gm, gs := tc.good(t, current, recovery)
			res, err := Check(context.Background(), mirrorConfig(store, keys, serveManifest(t, bm, bs), serveManifest(t, gm, gs)))
			if err != nil {
				t.Fatalf("Check: %v", err)
			}
			if !res.Available || res.Stale || res.LatestVersion != "v1.2.3" {
				t.Fatalf("the second mirror must win, got %+v", res)
			}
			if store.seq != 8 {
				t.Fatalf("floor = %d, want the second mirror's 8 (sets %v)", store.seq, store.sets)
			}
		})
	}
}

// TestCheckFirstValidMirrorWins: a mirror with a valid fresh pair ends the
// walk; the next mirror is never contacted, even when it would carry a
// higher seq (first-valid, not highest-seq, semantics).
func TestCheckFirstValidMirrorWins(t *testing.T) {
	current, _, keys := genTestKeys(t)
	m1, s1 := signedPair(t, current, 7, nil)
	m2, s2 := signedPair(t, current, 9, func(doc map[string]any) { doc["version"] = "v2.0.0" })
	first, _ := countingServer(t, m1, s1)
	second, hits := countingServer(t, m2, s2)
	store := &memSeqStore{}
	res, err := Check(context.Background(), mirrorConfig(store, keys, first, second))
	if err != nil || res.LatestVersion != "v1.2.3" {
		t.Fatalf("first mirror must win: %+v, %v", res, err)
	}
	if *hits != 0 {
		t.Fatalf("second mirror got %d requests, want none", *hits)
	}
	if store.seq != 7 {
		t.Fatalf("floor = %d, want 7", store.seq)
	}
}

// TestCheckAllMirrorsRefused: when every mirror's pair is refused the error
// carries every mirror's failure (errors.Is still finds each sentinel) and
// no state moves.
func TestCheckAllMirrorsRefused(t *testing.T) {
	current, _, keys := genTestKeys(t)
	tm, ts := signedPair(t, current, 8, nil)
	tm = bytes.Clone(tm)
	tm[len(tm)/2] ^= 0x01
	rm, rs := signedPair(t, current, 5, nil)
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	t.Cleanup(down.Close)
	store := &memSeqStore{seq: 7}
	_, err := Check(context.Background(), mirrorConfig(store, keys, serveManifest(t, tm, ts), serveManifest(t, rm, rs), down))
	if err == nil {
		t.Fatal("want an error when every mirror is refused")
	}
	if !errors.Is(err, ErrRollback) {
		t.Fatalf("errors.Is(err, ErrRollback) = false: %v", err)
	}
	for _, want := range []string{"all manifest mirrors failed", "signature verification failed", "500"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q lacks %q", err, want)
		}
	}
	if len(store.sets) != 0 || len(store.revoked) != 0 {
		t.Fatalf("refused pairs must change nothing: sets=%v revoked=%X", store.sets, store.revoked)
	}
}

// TestCheckInconclusiveFallback: with no better mirror, a verified but
// inconclusive answer (here: expired) is still the result — the check is
// fail-soft, not failed, as before mirror fallthrough.
func TestCheckInconclusiveFallback(t *testing.T) {
	current, _, keys := genTestKeys(t)
	em, es := signedPair(t, current, 7, func(doc map[string]any) { doc["expires_at"] = "2026-01-01T00:00:00Z" })
	bm, bs := signedPair(t, current, 8, nil)
	bm = bytes.Clone(bm)
	bm[len(bm)/2] ^= 0x01
	store := &memSeqStore{}
	res, err := Check(context.Background(), mirrorConfig(store, keys, serveManifest(t, em, es), serveManifest(t, bm, bs)))
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if !res.Stale || res.Available || res.LatestVersion != "v1.2.3" {
		t.Fatalf("want the first mirror's stale result, got %+v", res)
	}
}

// TestCheckRevocationAcrossMirrors: a recovery-signed manifest accepted from
// one mirror retires the listed key at once, so the next mirror's manifest
// signed by that key is refused within the same check — fallthrough cannot
// be used to slip a revoked key past the revocation.
func TestCheckRevocationAcrossMirrors(t *testing.T) {
	current, recovery, keys := genTestKeys(t)
	currentID := keys[0].pub.ID()
	// Expired, so the walk goes on to the second mirror.
	rm, rs := signedPair(t, recovery, 8, func(doc map[string]any) {
		doc["expires_at"] = "2026-01-01T00:00:00Z"
		doc["revoke_key_ids"] = []string{keyIDHex(currentID)}
	})
	cm, cs := signedPair(t, current, 9, func(doc map[string]any) { doc["version"] = "v9.9.9" })
	store := &memSeqStore{seq: 7}
	res, err := Check(context.Background(), mirrorConfig(store, keys, serveManifest(t, rm, rs), serveManifest(t, cm, cs)))
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if res.VerifiedKey != KeyRecovery || !res.Stale || res.LatestVersion != "v1.2.3" {
		t.Fatalf("want the recovery mirror's stale result, got %+v", res)
	}
	if fmt.Sprint(store.revoked) != fmt.Sprint([]uint64{currentID}) {
		t.Fatalf("revoked = %X, want %X", store.revoked, currentID)
	}
	if store.seq != 8 {
		t.Fatalf("floor = %d, want 8 (the revoked-key manifest must not move it)", store.seq)
	}
}

// TestCheckStoreErrorStopsMirrorWalk: a failing local state store is not a
// mirror problem; the check ends without trying the next mirror.
func TestCheckStoreErrorStopsMirrorWalk(t *testing.T) {
	current, _, keys := genTestKeys(t)
	m, s := signedPair(t, current, 8, nil)
	first, _ := countingServer(t, m, s)
	second, hits := countingServer(t, m, s)
	store := &memSeqStore{loadErr: errors.New("disk on fire")}
	_, err := Check(context.Background(), mirrorConfig(store, keys, first, second))
	if err == nil || !strings.Contains(err.Error(), "disk on fire") {
		t.Fatalf("want the store error, got %v", err)
	}
	if *hits != 0 {
		t.Fatalf("second mirror got %d requests after a store error, want none", *hits)
	}
}

func TestCheckBadSignature(t *testing.T) {
	current, _, keys := genTestKeys(t)
	manifest, sig := signDoc(t, current, checkManifestDoc())
	tampered := bytes.Clone(manifest)
	tampered[len(tampered)/2] ^= 0x01
	srv := serveManifest(t, tampered, sig)

	store := &memSeqStore{}
	_, err := Check(context.Background(), checkConfig(srv, store, keys, "v1.0.0"))
	if err == nil || !strings.Contains(err.Error(), "signature verification failed") {
		t.Fatalf("want a signature failure, got %v", err)
	}
	if len(store.sets) != 0 {
		t.Fatalf("verify failure must not persist seq, got %v", store.sets)
	}
}

func TestCheckManifestOverSizeCap(t *testing.T) {
	_, _, keys := genTestKeys(t)
	huge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(bytes.Repeat([]byte("x"), maxManifestSize+1))
	}))
	t.Cleanup(huge.Close)
	store := &memSeqStore{}
	cfg := checkConfig(huge, store, keys, "v1.0.0")
	if _, err := Check(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "cap") {
		t.Fatalf("want the size-cap error, got %v", err)
	}
}

func TestCheckSignatureOverSizeCap(t *testing.T) {
	current, _, keys := genTestKeys(t)
	manifest, _ := signDoc(t, current, checkManifestDoc())
	mux := http.NewServeMux()
	mux.HandleFunc("/update.json", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(manifest)
	})
	mux.HandleFunc("/update.json.minisig", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(bytes.Repeat([]byte("x"), maxSignatureSize+1))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	cfg := checkConfig(srv, &memSeqStore{}, keys, "v1.0.0")
	if _, err := Check(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "cap") {
		t.Fatalf("want the signature size-cap error, got %v", err)
	}
}

// TestCheckUnsupportedSchemaSoft pins the schema gate as a soft outcome: a
// signature-verified manifest of a future schema is "nothing for this
// daemon", never a failed check — an old daemon must keep reporting quiet
// success after a schema bump.
func TestCheckUnsupportedSchemaSoft(t *testing.T) {
	current, _, keys := genTestKeys(t)
	doc := checkManifestDoc()
	doc["schema"] = 2
	manifest, sig := signDoc(t, current, doc)
	srv := serveManifest(t, manifest, sig)

	store := &memSeqStore{}
	res, err := Check(context.Background(), checkConfig(srv, store, keys, "v1.0.0"))
	if err != nil {
		t.Fatalf("a future schema must not fail the check, got %v", err)
	}
	if res.Available || res.Stale || res.Artifact != nil || res.LatestVersion != "" {
		t.Fatalf("future schema result must carry nothing, got %+v", res)
	}
	if !res.CheckedAt.Equal(testNow) {
		t.Fatalf("CheckedAt = %v, want %v", res.CheckedAt, testNow)
	}
	if len(store.sets) != 0 {
		t.Fatalf("future schema must not persist seq, got %v", store.sets)
	}
}

// TestCheckRequestPrivacy pins the request shape: the one static generic
// UA, and no query parameters or other identifying headers.
func TestCheckRequestPrivacy(t *testing.T) {
	current, _, keys := genTestKeys(t)
	manifest, sig := signDoc(t, current, checkManifestDoc())
	var userAgents []string
	mux := http.NewServeMux()
	mux.HandleFunc("/update.json", func(w http.ResponseWriter, r *http.Request) {
		userAgents = append(userAgents, r.UserAgent())
		if r.URL.RawQuery != "" {
			t.Errorf("request carried query %q", r.URL.RawQuery)
		}
		_, _ = w.Write(manifest)
	})
	mux.HandleFunc("/update.json.minisig", func(w http.ResponseWriter, r *http.Request) {
		userAgents = append(userAgents, r.UserAgent())
		if r.URL.RawQuery != "" {
			t.Errorf("signature request carried query %q", r.URL.RawQuery)
		}
		_, _ = w.Write(sig)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	if _, err := Check(context.Background(), checkConfig(srv, &memSeqStore{}, keys, "v1.0.0")); err != nil {
		t.Fatalf("Check: %v", err)
	}
	if len(userAgents) != 2 {
		t.Fatalf("want 2 requests, saw %d", len(userAgents))
	}
	for _, ua := range userAgents {
		if ua != checkUserAgent {
			t.Fatalf("User-Agent %q, want the static constant", ua)
		}
	}
}

func TestCheckConfigValidation(t *testing.T) {
	base := Config{
		CurrentVersion: "v1.0.0",
		ManifestURLs:   []string{"http://198.51.100.1/update.json"},
		Transport:      http.DefaultTransport,
		SeqStore:       &memSeqStore{},
	}
	cases := []struct {
		name   string
		mutate func(cfg *Config)
	}{
		{"no urls", func(cfg *Config) { cfg.ManifestURLs = nil }},
		{"nil transport", func(cfg *Config) { cfg.Transport = nil }},
		{"nil seq store", func(cfg *Config) { cfg.SeqStore = nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			tc.mutate(&cfg)
			if _, err := Check(context.Background(), cfg); err == nil {
				t.Fatal("want a config error, got nil")
			}
		})
	}
}

// TestCheckFixtureEndToEnd runs Check against the static signed fixture
// with the COMPILED-IN dev keys (no injected key set) — the whole chain as
// shipped. Artifact expectations follow the fixture's platform table.
func TestCheckFixtureEndToEnd(t *testing.T) {
	manifest := fixtureManifest(t)
	sig, err := os.ReadFile("testdata/update.json.minisig")
	if err != nil {
		t.Fatalf("read fixture signature: %v", err)
	}
	var parsed minisign.Signature
	if err := parsed.UnmarshalText(sig); err != nil {
		t.Fatalf("parse fixture signature: %v", err)
	}
	keys, err := trustedKeys()
	if err != nil {
		t.Fatalf("trustedKeys: %v", err)
	}
	if keys[0].pub.ID() != parsed.KeyID {
		t.Skipf("fixture signed by key %X, compiled-in current key is %X — re-sign testdata/update.json with the current secret key (command in keys.go) to re-pin this test",
			parsed.KeyID, keys[0].pub.ID())
	}
	srv := serveManifest(t, manifest, sig)
	store := &memSeqStore{}
	cfg := checkConfig(srv, store, nil, "v1.0.0")
	res, err := Check(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if !res.Available || res.Stale {
		t.Fatalf("fixture must announce v1.2.3: %+v", res)
	}
	if res.LatestVersion != "v1.2.3" || res.VerifiedKey != KeyCurrent {
		t.Fatalf("unexpected result: %+v", res)
	}
	wantInstaller := runtime.GOOS == "windows" && runtime.GOARCH == "amd64"
	if gotInstaller := res.Artifact != nil; gotInstaller != wantInstaller {
		t.Fatalf("Artifact = %+v, want installer=%v on %s/%s",
			res.Artifact, wantInstaller, runtime.GOOS, runtime.GOARCH)
	}
	if fmt.Sprint(store.sets) != fmt.Sprint([]uint64{7}) {
		t.Fatalf("seq sets = %v, want [7]", store.sets)
	}
}

func TestNormalizeCurrentVersion(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"v1.2.3", "v1.2.3"},
		{"v0.1.0.r12.gabc1234", "v0.1.0"},
		{"v0.0.0-abc1234", ""}, // CI untagged build: the no-version sentinel, never compared
		{"v0.0.0", ""},
		{"dev", ""},
		{"1.2.3", ""},                      // v-prefix required
		{"v0.1.0.alpha.8.r5.gabc1234", ""}, // prerelease-tag describe: not semver after the strip
		{"", ""},
	}
	for _, tc := range cases {
		if got := normalizeCurrentVersion(tc.in); got != tc.want {
			t.Errorf("normalizeCurrentVersion(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestSelectArtifact(t *testing.T) {
	m := &Manifest{Artifacts: []Artifact{
		{OS: "windows", Arch: "amd64", Kind: KindInstaller},
		{OS: "linux", Arch: "amd64", Kind: KindNone},
	}}
	cases := []struct {
		goos, goarch string
		wantKind     string
		wantNil      bool
	}{
		{"windows", "amd64", KindInstaller, false},
		{"linux", "amd64", KindNone, false},
		{"linux", "arm64", "", true},
		{"darwin", "arm64", "", true},
	}
	for _, tc := range cases {
		got := selectArtifact(m, tc.goos, tc.goarch)
		if (got == nil) != tc.wantNil {
			t.Fatalf("selectArtifact(%s/%s) = %+v, want nil=%v", tc.goos, tc.goarch, got, tc.wantNil)
		}
		if got != nil && got.Kind != tc.wantKind {
			t.Fatalf("selectArtifact(%s/%s).Kind = %q, want %q", tc.goos, tc.goarch, got.Kind, tc.wantKind)
		}
	}
}
