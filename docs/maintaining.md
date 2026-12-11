# Maintaining

Working notes for building, verifying, and releasing iron-link. User-facing
documentation stays in the [README](../README.md); the update system has its
own page, [`updates.md`](updates.md).

## Verification gates

`scripts/check.sh` runs `go vet` + `go test` (including the Go side of the
wire contract), a 3-OS cross-build, a check that `THIRD_PARTY_LICENSES`
lists exactly the Go modules the release builds link, together with its
copy `client-flutter/assets/licenses/go-modules.txt` that the client's
license page reads (after a dependency change, regenerate both with
`python3 scripts/gen-go-licenses.py`) and, when
a Dart SDK is on `PATH`, a `dart format` check of the client; `cd client-flutter && flutter analyze
&& flutter test` covers the rest of the client. Run both before pushing
daemon, wire or client changes. Format client code with
`dart format lib test` from `client-flutter/`.

`contract/fixtures/` pins the wire protocol. Any protocol change updates the
fixtures together with both language tables — Go in
`daemon-go/internal/api/contract_test.go`, Dart in
`client-flutter/test/contract_test.dart` — and needs a daemon rebuild for
live runs: a bare restart keeps the stale binary, which then fails the
contract against the new client.

The live TUN and real-node tests are gated behind root plus environment
variables and skip themselves otherwise (see [Real-node checks](#real-node-checks));
anything byte-exact under a
signature or hash (`updates/`, the update testdata) is pinned `-text` in
`.gitattributes` so a CRLF checkout cannot break verification.

## Real-node checks

`daemon-go/internal/engine/` holds tests that carry traffic through real
nodes (`TestRealNode*`, `TestRuntimeRealNode204`). They skip unless
`IRON_LINK_TEST_NODE_URL` is set to either one share link or the path of a
plain-text file with one link per line; blank lines and lines starting with
`#` are ignored. The value stays in the environment rather than on the
command line because a link carries credentials and a process's arguments
are visible to other users. An unreadable file or an unparsable line fails
the test; the error names the line number, not the link.

Each node runs as a subtest named after the link's fragment (characters
other than letters, digits, `-`, `_` and `.` become `_`; a link without a
fragment is `node<N>`). Tests where the core matters add one subtest per core
eligible for the node, named `SingBox` or `Xray`, so the names form
`TestX/<node>/<core>`. Run from `daemon-go/`:

```sh
TAGS="with_gvisor,with_utls,with_clash_api,with_quic"
export IRON_LINK_TEST_NODE_URL=$HOME/nodes.txt   # or a single share link

go test -tags "$TAGS" -run 'TestRealNode' -v ./internal/engine/
go test -tags "$TAGS" -run 'TestRealNodeViaSocks$/my-node' -v ./internal/engine/
go test -tags "$TAGS" -run 'TestRealNodeUniversalLatency/my-node/Xray' -v ./internal/engine/
```

`TestRealNodeDiagnose` takes two optional test flags after `-args`:
`-diag.control-sni` (comma-separated hostnames for the TLS stage's controls)
and `-diag.bulk-url` (overrides the bulk-download URL):

```sh
go test -tags "$TAGS" -run TestRealNodeDiagnose -v ./internal/engine/ \
  -args -diag.control-sni=example.com,www.example.com -diag.bulk-url=https://example.com/blob
```

`TestRuntimeRealNode204` opens a TUN with `auto_route` and hijacks host
traffic, so it additionally needs root and `IRON_LINK_RUNTIME_TEST=1`:

```sh
sudo --preserve-env=IRON_LINK_TEST_NODE_URL IRON_LINK_RUNTIME_TEST=1 \
  go test -tags "$TAGS" -run TestRuntimeRealNode204 -v ./internal/engine/
```

## Session load checks

`daemon-go/cmd/iron-link-daemon/stress_*_test.go` hold a stress and soak
suite that drives the manager and both embedded cores in SOCKS mode against
mock nodes and an HTTP target on 127.0.0.1. Nothing leaves the host. The short
workload (about 15 s) runs as part of `scripts/check.sh`; `-short` skips it.
The long mode is opt-in (run from `daemon-go/`):

```sh
IRON_LINK_SOAK=1 go test -tags "with_gvisor,with_utls,with_clash_api,with_quic" \
  -run '^TestSession(Soak|Stress)$' -v -timeout 60m ./cmd/iron-link-daemon/
```

`IRON_LINK_SOAK_CYCLES`, `IRON_LINK_STRESS_CONNS` and `IRON_LINK_STRESS_SECS`
override the long-mode cycle count, worker count and storm duration. A leak
failure prints the baseline and current goroutine / descriptor / heap figures
and the largest goroutine stack groups.

Throughput (direct vs the xray bridge, native VLESS and native Shadowsocks;
MB/s, no thresholds):

```sh
go test -tags "with_gvisor,with_utls,with_clash_api,with_quic" -run '^$' \
  -bench '^BenchmarkSessionThroughput$' ./cmd/iron-link-daemon/
```

## CI

`.github/workflows/build.yml` runs on manual dispatch (the normal path —
commits accumulate and are built when wanted) and on `v*` tags. A dispatch
run may stamp a real test version through the `version` input; otherwise the
build carries the `0.0.0-<sha>` sentinel, which the update check treats as
"unstamped, never compare". A tag build additionally refuses to ship dev
update keys, generates the release notes from the commit log since the
previous stable tag, creates the GitHub release with the bundles and the
Windows installer, and attaches `update.json.draft`.

`.github/workflows/publish-update.yml` fires when a signed manifest pair
lands in `updates/` on `main`: it re-verifies the signature against the
compiled-in public keys, refuses a `seq` that does not increase over the
manifest before the last commit that changed it (`scripts/check-update-seq.sh`,
which also runs locally from the repository root), uploads the pair to
the matching release's assets. All workflow actions are pinned by commit SHA.

## Versioning

The version is stamped at build time — `-X main.version` into the daemon,
`--dart-define=IRON_LINK_VERSION` into the client, `/DAppVersion` into the
Windows installer — and `vX.Y.Z` tags are the source of truth. A tag with a
pre-release suffix (`v1.2.0-alpha.1`) is marked as a GitHub pre-release and
is excluded from stable release-notes ranges. A tag build also stamps
`-X main.updateSeqFloor` with the update manifest `seq` published at build
time (read from `main`; 0 with a warning when unreachable, 0 on dispatch
builds) — the daemon's minimum accepted manifest `seq` (docs/updates.md).

## Releases

The release and update-publication procedure — tag push, offline signing,
committing the manifest pair to `updates/` on `main` — is in
[`updates.md`](updates.md).

## Packaging

- **Windows** — the Inno Setup installer
  (`packaging/windows/iron-link.iss`) is built by CI; it carries both halves
  and registers the daemon as an auto-start service.
- **Linux** — the release tarball is the canonical artifact: daemon +
  `gui/` (the Flutter bundle) + systemd unit + desktop entry + icon +
  license texts, assembled by the CI Linux leg. Any package format wraps
  it.
- **macOS** — the release tarball carries the daemon, `iron-link.app` and
  the launchd unit template; its `install.sh` installs all three. The bundle
  is ad-hoc signed and not notarized — `packaging/bundle/macos/INSTALL.md` covers
  what that means for users. The CI macOS leg also builds
  `iron-link-<version>-darwin-arm64.pkg` (`packaging/macos/build-pkg.sh`):
  the same three pieces plus pre/postinstall scripts that stop the daemon,
  wire the launchd unit to the console user and start it again. The
  Homebrew cask in the `homebrew-iron-link` tap wraps that pkg; after a
  release, bump its `version` and `sha256` (from the pkg's `.sha256` asset).
  Brew quarantines the downloaded pkg only, not the files it installs, so
  the unsigned app opens without a Gatekeeper prompt.
