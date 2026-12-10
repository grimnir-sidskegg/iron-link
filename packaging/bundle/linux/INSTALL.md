# iron-link — install (Linux)

This bundle contains:

- `iron-link-daemon` — the privileged background service that runs the
  tunnel (Go; `sing-box` and `xray` are embedded in it, there are no separate
  cores).
- `gui/` — the desktop app (`gui/iron_link_flutter`), runnable in place.
- `systemd/iron-link.service`, `iron-link.desktop`, `iron-link.png` — the
  service unit, menu entry and icon a package wraps.

## Full install (systemd service)

Registers the daemon as a root service that starts at boot and puts the app
in the menu. Run from this directory, replacing `$USER` if the app runs as a
different user:

```sh
sudo install -Dm755 iron-link-daemon /usr/bin/iron-link-daemon
sudo install -d /usr/lib/iron-link && sudo cp -r gui/. /usr/lib/iron-link/
sudo ln -sf /usr/lib/iron-link/iron_link_flutter /usr/bin/iron-link
sudo install -Dm644 systemd/iron-link.service /etc/systemd/system/iron-link.service
sudo install -Dm644 iron-link.desktop /usr/share/applications/iron-link.desktop
sudo install -Dm644 iron-link.png /usr/share/icons/hicolor/256x256/apps/iron-link.png

sudo groupadd -rf iron-link && sudo usermod -aG iron-link "$USER"
sudo install -d /etc/iron-link
echo "IRON_LINK_CONFIG_DIR=$HOME/.config/iron-link" | sudo tee /etc/iron-link/config.env
sudo systemctl daemon-reload && sudo systemctl enable --now iron-link
```

Log out and back in (or run `newgrp iron-link`) so the group membership takes
effect; until then the app cannot reach `/run/iron-link/iron-link.sock`.

## Run from this bundle

The daemon runs in the foreground in its own terminal; closing that terminal
stops it. Start it, then the app:

```sh
sudo ./iron-link-daemon        # sudo for a TUN session; proxy-only needs none
./gui/iron_link_flutter
```

The daemon resolves its socket and config dir to the *invoking* user (under
`sudo` it uses `SUDO_UID`'s home), so the unprivileged app talks to it
directly. Run exactly ONE daemon at a time.

## install.sh

```sh
./install.sh
```

Copies the daemon to `~/.local/bin` (override with `BIN_DIR=…`) and grants it
`cap_net_admin,cap_net_raw` with `setcap` (sudo once). It does not register a
service: the daemon is still started by hand as above. In this no-root mode
DNS configuration through systemd-resolved may ask for authentication on
activation — running the daemon under `sudo` avoids that.

## Logs

The daemon writes its log to `/var/log/iron-link` when it runs as root
(`daemon-*.log`, rotated at 5 MB, the last four kept; readable by root and the
`iron-link` group only, since it records the visited domains). A daemon run
without root falls back to `~/.local/state/iron-link/logs`. As a service the
same lines also reach the journal (`journalctl -u iron-link`). The app shows
the log and saves a copy of it through the daemon.

## Uninstall

`./install.sh --uninstall` removes the daemon from `BIN_DIR`. Delete
`~/.config/iron-link` (and `/var/log/iron-link`) for a clean slate.
