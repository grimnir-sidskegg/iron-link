#!/usr/bin/env bash
# Local verification gate for the Go daemon (docs/maintaining.md), plus the
# client's formatting check. Run this before committing daemon-go, wire or
# client changes:
#   scripts/check.sh
#
# Covers: go vet (host and GOOS=windows — the service code is Windows-only and
# a cross-build alone does not vet it), unit tests (live TUN/node tests are
# env-gated and skip themselves; the Go wire-contract fixture suite runs here
# too), and the 3-OS cross-build matrix (green Linux != green Windows — the
# sing-tun pin burned us once). The Dart half of the wire contract lives in
# client-flutter/ (run `flutter test` there).
set -euo pipefail
cd "$(dirname "$0")/.."

# The canonical shipping tag set. with_quic gates sing-box's QUIC outbounds
# (hysteria2/tuic/hysteria); building/testing UNtagged hides tag-gated breakage,
# so the gate must carry the same tags the shipped binary does.
TAGS="with_gvisor,with_utls,with_clash_api,with_quic"

echo "== go vet (-tags ${TAGS})"
(cd daemon-go && go vet -tags "$TAGS" ./...)

echo "== go test (unit; live tests skip without IRON_LINK_RUNTIME_TEST etc.)"
(cd daemon-go && go test -tags "$TAGS" ./...)

echo "== go vet (GOOS=windows, CGO_ENABLED=0)"
(cd daemon-go && CGO_ENABLED=0 GOOS=windows go vet -tags "$TAGS" ./...)

echo "== cross-build matrix (CGO_ENABLED=0)"
for goos in linux windows darwin; do
  echo "   -- GOOS=${goos}"
  (cd daemon-go && CGO_ENABLED=0 GOOS="${goos}" go build -tags "$TAGS" ./...)
done

# Part 1 of THIRD_PARTY_LICENSES must list exactly the modules the release
# builds link (a dependency bump changes the set).
echo "== THIRD_PARTY_LICENSES (Go modules, check only)"
python3 scripts/gen-go-licenses.py --check

# The client's formatting. The SDK constraint is >= 3.7, so `dart format`
# uses the tall style; a tree that drifts from it turns every later format
# run into a whole-project diff. Skipped when no Dart SDK is installed.
if command -v dart >/dev/null 2>&1; then
  echo "== dart format (client-flutter, check only)"
  (cd client-flutter && dart format --output=none --set-exit-if-changed lib test)
else
  echo "== dart format skipped (no dart on PATH)"
fi

echo "OK — all checks green"
