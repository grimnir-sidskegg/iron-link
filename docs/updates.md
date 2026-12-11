# Updates

How iron-link ships and applies its own updates.

## Behavior

The daemon checks a signed update manifest about once a day and caches the
verdict; the client reads it back and shows a banner when a newer version
exists. The check goes through the running session's tunnel when there is
one, otherwise over a TUN-exempt direct connection. An unreachable or blocked
manifest host is logged and otherwise ignored — nothing retries, nothing
prompts.

- **Windows** — the daemon downloads the installer into
  `%ProgramData%\iron-link\updates` (a directory only the service writes),
  verifies it, and the client launches it: one click, one UAC prompt. The
  installer stops the service, replaces both halves, starts the service again
  and relaunches the client.
- **Linux** — notify-only: the install is managed outside the app, so the
  app never replaces it. Update from the release tarball; the banner carries
  the release notes link.
- **macOS** — notify-only: the banner and the release notes link. A
  Homebrew install updates with `brew upgrade --cask iron-link`, which
  replaces the app and the daemon and restarts the daemon.

Three settings govern it, all on by default:

| setting | effect |
|---|---|
| `auto_update` | the daily background check; a manual "Check now" works regardless |
| `update_via_tunnel` | use the running session's outbound for the check and the download |
| `update_via_direct` | otherwise — or with no session — connect directly, exempt from the TUN |

With both transport settings off nothing is fetched at all, including manual
checks and downloads. The request carries no identifiers — no version, no
machine id, no query string — under a static browser User-Agent, on a ~24 h
cadence with ±10% jitter.

The manifest is published on more than one mirror (the `main` branch first,
the latest release's assets second), tried in order. A mirror is skipped
when its pair cannot be fetched and also when the pair is refused — bad or
revoked signature, a `seq` rollback — so one broken or stale mirror cannot
block the check while another serves the current manifest. Every check runs
on every mirror's pair; nothing is relaxed. The first mirror with a fresh
stable-channel manifest wins and later mirrors are not contacted (mirrors
are not compared by `seq`). An expired or foreign-channel manifest is kept
aside and used only if no later mirror does better. A verified pair's
effects (the new `seq` floor, a key revocation) apply before the next
mirror is tried. When every mirror fails, the logged error lists each
mirror's failure in order.

## Integrity

Integrity does not depend on the hosting origin. The manifest is
minisign-signed with an offline key; the daemon carries two public keys (a
routine `current` key and a `recovery` key for rotation). A recovery-signed
manifest retires the keys it lists in its signed `revoke_key_ids` field
(16-hex-digit minisign key ids) on every daemon that verifies it: from then
on manifests signed by a retired key are refused, so that daemon accepts
only recovery-signed manifests until a build carrying new keys is installed.
The list is explicit so the announced build, which carries the new key and
reads the same manifest, never retires its own key. The recovery key is
never retired, a recovery manifest without the list retires nothing, and the
field is ignored on a current-signed manifest. Daemons up to v0.3.2 ignore
the field and retire every key but `recovery` on any recovery-signed
manifest. A monotonic `seq`, mirrored in the signature's trusted comment,
rejects replayed older manifests: the daemon persists the highest `seq` it
has accepted and refuses anything lower. A release build also carries a
compiled-in floor — the `seq` that was published when it was built — so a
fresh install, which has nothing persisted yet, refuses older manifests from
its first check. Both floors are inclusive (a manifest whose `seq` equals the
floor is accepted, so the manifest published at build time stays valid; the
release's own manifest carries the next `seq`), and the higher of the two
applies. Unstamped and dispatch builds carry floor 0.
The installer is pinned by `sha256` and size, and re-hashed right before the
client launches it.

## Testing against a local manifest

`IRON_LINK_UPDATE_URL` (a comma-separated list) replaces the built-in manifest
URL; plain `http://` is accepted under the override only. Serve a directory
holding `update.json` and `update.json.minisig` (signed with
`scripts/sign-update.sh`) from any static HTTP server and point the daemon at
it:

- foreground: `IRON_LINK_UPDATE_URL=http://198.51.100.1:8000/update.json ./bin/iron-link-daemon`
- Windows service: set the variable in the shell that runs
  `iron-link-daemon.exe install`, then restart the service — `install` bakes
  it into the service environment next to `IRON_LINK_CONFIG_DIR`. Every
  `install` rebuilds that environment from its own shell, and the installer
  runs one on each (re)install, in-app updates included, so repeat the command
  afterwards or the override is gone
- Linux service: add the line to `/etc/iron-link/config.env` (the unit's
  `EnvironmentFile`) and restart the service

## Release procedure (maintainer)

1. `git tag vX.Y.Z && git push origin vX.Y.Z` — CI builds, generates the
   release notes from the commit log, and attaches `update.json.draft`.
2. Review the draft, rename it to `update.json`, and sign:
   `scripts/sign-update.sh update.json <current.key>`. The script header
   documents what to review and the checks it enforces.
3. Commit the signed pair to `updates/` on `main` and push (the script
   prints the commands); the publish-update workflow verifies it, refuses a
   `seq` that does not increase over the manifest it replaces, and mirrors it
   to the release assets and the legacy `updates` branch. The manifest
   commit may share a push with other commits, in any order: the `seq` gate
   (`scripts/check-update-seq.sh`) compares against the manifest as it was
   before the last commit that changed it, not against `HEAD^`.

A bad release is rolled forward — a new, higher version with the next `seq`
— never rolled back: daemons reject a manifest whose `seq` or version goes
backwards.
