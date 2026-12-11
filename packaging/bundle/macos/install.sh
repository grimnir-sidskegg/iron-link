#!/bin/sh
# iron-link installer (macOS). The daemon embeds its cores — there is no
# cores/ dir. `./install.sh --uninstall` reverses it.
#
# Installs the daemon to /usr/local/bin, the app to /Applications, and
# registers the daemon as a launchd LaunchDaemon (root, auto-start; the control
# socket is handed to the installing user). Bundles are not notarized, so the
# quarantine flag a browser download carries is removed first — see INSTALL.md.
set -eu

HERE=$(cd "$(dirname "$0")" && pwd)

# macOS paths. The daemon runs as root (a TUN needs it) and serves ONE user:
# whoever runs this script (or invoked sudo for it). Its control socket lands
# in that user's config dir, owned by them.
DAEMON_DST=/usr/local/bin/iron-link-daemon
APP_DST=/Applications/iron-link.app
LABEL=org.iron-link.daemon
PLIST_DST=/Library/LaunchDaemons/$LABEL.plist
LOG_DIR=/Library/Logs/iron-link

darwin_user() {
    U=${SUDO_USER:-$(id -un)}
    U_UID=$(id -u "$U")
    U_GID=$(id -g "$U")
    U_HOME=$(dscl . -read "/Users/$U" NFSHomeDirectory 2>/dev/null | awk '{print $2}')
    [ -n "$U_HOME" ] || U_HOME=$(eval echo "~$U")
    CONFIG_DIR="$U_HOME/Library/Application Support/iron-link"
    SOCK="$CONFIG_DIR/iron-link.sock"
}

# as_user CMD… runs CMD as the target user, also when this script itself runs
# under sudo — the access check must see what the app will see.
as_user() {
    if [ "$(id -u)" = "$U_UID" ]; then "$@"; else sudo -u "$U" -- "$@"; fi
}

# The daemon hands a config dir it creates to the user, but older daemons
# left it root 0700 — the user then cannot reach the socket inside it. Create
# it (or repair one left behind that way) owned by the user, 0700, before the
# daemon starts. Only the dir itself is touched; its contents (config, state,
# log) are kept as they are.
prepare_config_dir() {
    sudo mkdir -p "$CONFIG_DIR"
    sudo chown "$U_UID:$U_GID" "$CONFIG_DIR"
    sudo chmod 0700 "$CONFIG_DIR"
}

# probe_socket connects to the control socket as the target user and sends a
# `status` request (4-byte big-endian length + JSON); success = a reply.
probe_socket() {
    reply=$(printf '\000\000\000\024{"command":"status"}' \
        | as_user nc -U -w 3 "$SOCK" 2>/dev/null | wc -c) || return 1
    [ "$reply" -gt 4 ]
}

# report_failure explains a daemon that did not answer: launchd state, owner
# and mode of the config dir and socket, the tail of the daemon's log.
report_failure() {
    if sudo test -S "$SOCK"; then
        echo "error: the daemon is up but $U cannot connect to $SOCK" >&2
        as_user test -x "$CONFIG_DIR" \
            || echo "  $U cannot enter $CONFIG_DIR" >&2
    else
        echo "error: the daemon did not start (no control socket at $SOCK)" >&2
    fi
    echo "--- launchd (system/$LABEL)" >&2
    sudo launchctl print "system/$LABEL" 2>/dev/null \
        | grep -E '^[[:space:]]*(state|pid|last exit code|runs) =' >&2 \
        || echo "  not loaded" >&2
    echo "--- ownership and mode" >&2
    sudo ls -ld "$CONFIG_DIR" >&2 2>&1 || true
    sudo ls -l "$SOCK" >&2 2>&1 || true
    # The daemon's own log rotates (daemon-<UTC start>.log, newest sorts
    # last); stderr.log holds only what bypasses it (Go runtime panics).
    newest=$(sudo ls "$LOG_DIR" 2>/dev/null | grep '^daemon-.*\.log$' | tail -n 1)
    if [ -n "$newest" ]; then
        echo "--- $LOG_DIR/$newest (last 20 lines)" >&2
        sudo tail -n 20 "$LOG_DIR/$newest" >&2 2>&1 || true
    fi
    echo "--- $LOG_DIR/stderr.log (last 20 lines)" >&2
    sudo tail -n 20 "$LOG_DIR/stderr.log" >&2 2>&1 || true
}

darwin_install() {
    darwin_user
    if [ "$U_UID" = 0 ]; then
        echo "error: run ./install.sh as the user who will use the app (sudo is fine)" >&2
        exit 1
    fi
    # A browser download is quarantined; Gatekeeper then refuses the
    # (unsigned) app and stalls the daemon's first exec behind a dialog.
    # Dropping the flag is what "Open Anyway" would do, for the whole bundle.
    xattr -dr com.apple.quarantine "$HERE" 2>/dev/null || true

    echo "→ daemon → $DAEMON_DST (sudo)"
    sudo install -d /usr/local/bin
    sudo install -m 0755 "$HERE/iron-link-daemon" "$DAEMON_DST"

    if [ -d "$HERE/iron-link.app" ]; then
        echo "→ app → $APP_DST (sudo)"
        sudo rm -rf "$APP_DST"
        sudo ditto "$HERE/iron-link.app" "$APP_DST"
    fi

    PLIST_SRC="$HERE/launchd/$LABEL.plist"
    [ -f "$PLIST_SRC" ] || PLIST_SRC="$HERE/../../launchd/$LABEL.plist"
    echo "→ launchd $LABEL (root daemon, serves $U)"
    sudo launchctl bootout "system/$LABEL" 2>/dev/null || true
    prepare_config_dir
    # launchd opens the stderr capture before the daemon runs, and does not
    # create its directory. Root-only: the logs hold browsing history.
    sudo install -d -o root -g wheel -m 0750 "$LOG_DIR"
    sed -e "s#__CONFIG_DIR__#$CONFIG_DIR#g" \
        -e "s#__UID__#$U_UID#g" \
        -e "s#__GID__#$U_GID#g" "$PLIST_SRC" | sudo tee "$PLIST_DST" >/dev/null
    sudo chown root:wheel "$PLIST_DST"
    sudo chmod 0644 "$PLIST_DST"
    sudo launchctl bootstrap system "$PLIST_DST"

    i=0
    until probe_socket; do
        i=$((i + 1))
        if [ $i -ge 20 ]; then report_failure; exit 1; fi
        sleep 0.5
    done
    echo "daemon is up: $SOCK (reachable by $U)"
    echo
    echo "done. Launch iron-link from /Applications (or: open -a iron-link)."
    echo "The daemon is listed under System Settings → General → Login Items & Extensions."
}

darwin_uninstall() {
    darwin_user
    sudo launchctl bootout "system/$LABEL" 2>/dev/null || true
    sudo rm -f "$PLIST_DST" "$DAEMON_DST"
    sudo rm -rf "$APP_DST"
    echo "removed the daemon, its launchd unit and $APP_DST. Config kept: $CONFIG_DIR"
}

if [ "${1:-}" = "--uninstall" ]; then darwin_uninstall; else darwin_install; fi
