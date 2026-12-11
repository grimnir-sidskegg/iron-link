#!/bin/sh
# build-pkg.sh BUNDLE_DIR VERSION OUT_DIR
#
# Builds iron-link-VERSION-darwin-arm64.pkg (+ .sha256) from an assembled
# macOS bundle dir (assemble.py output: iron-link.app, iron-link-daemon,
# launchd/). This is the installer the Homebrew cask wraps; it is a plain
# flat pkg, unsigned like the rest of the macOS build.
#
# Payload: /Applications/iron-link.app, /usr/local/bin/iron-link-daemon and
# the launchd unit template in /usr/local/share/iron-link. The scripts/
# preinstall stops a running daemon; postinstall wires the template to the
# desktop user and (re)starts it.
set -eu

BUNDLE=$1
VERSION=$2
OUT=$3
HERE=$(cd "$(dirname "$0")" && pwd)
NAME="iron-link-$VERSION-darwin-arm64.pkg"

WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT
ROOT="$WORK/root"
mkdir -p "$ROOT/Applications" "$ROOT/usr/local/bin" "$ROOT/usr/local/share/iron-link"
ditto "$BUNDLE/iron-link.app" "$ROOT/Applications/iron-link.app"
install -m 0755 "$BUNDLE/iron-link-daemon" "$ROOT/usr/local/bin/iron-link-daemon"
install -m 0644 "$BUNDLE/launchd/org.iron-link.daemon.plist" "$ROOT/usr/local/share/iron-link/"

# Without this the installer may "relocate" the app (or a framework inside
# it) to wherever a copy with the same bundle id already lives, instead of
# /Applications. --analyze lists every bundle in the payload; pin them all.
pkgbuild --analyze --root "$ROOT" "$WORK/component.plist" >/dev/null
i=0
while /usr/libexec/PlistBuddy -c "Print :$i" "$WORK/component.plist" >/dev/null 2>&1; do
    /usr/libexec/PlistBuddy -c "Set :$i:BundleIsRelocatable false" "$WORK/component.plist"
    i=$((i + 1))
done

mkdir -p "$OUT"
pkgbuild --root "$ROOT" --component-plist "$WORK/component.plist" \
    --scripts "$HERE/scripts" \
    --identifier org.iron-link.pkg --version "$VERSION" \
    --install-location / "$OUT/$NAME"

( cd "$OUT" && shasum -a 256 "$NAME" > "$NAME.sha256" )
echo "built $OUT/$NAME"
cat "$OUT/$NAME.sha256"
