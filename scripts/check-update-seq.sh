#!/usr/bin/env bash
# Seq gate of the publish-update workflow: refuse a committed update manifest
# whose seq does not increase over the manifest it replaced.
#
#   scripts/check-update-seq.sh [manifest-path]   (default updates/update.json)
#
# Run from the repository root with full history (the workflow checks out
# with fetch-depth: 0). The new seq is the manifest at HEAD. The previous one
# is the manifest as it stood before the last commit that changed it — the
# parent of that commit — not simply HEAD^: in a push of several commits the
# manifest commit need not be the tip, and HEAD^ would then hold the new
# manifest itself. No previous version (the first publish) skips the gate.
# Clients reject a lower seq as a rollback, and an equal seq would leave two
# different manifests both valid, so the seq must strictly increase.
set -euo pipefail

file=${1:-updates/update.json}

new=$(git show "HEAD:$file" | jq -er .seq)
last=$(git log -n1 --format=%H HEAD -- "$file")
if [ -z "$last" ]; then
  echo "$file has no commit in the history of HEAD" >&2
  exit 1
fi

if ! git cat-file -e "$last^:$file" 2>/dev/null; then
  echo "no manifest before ${last:0:12} (first publish) — seq gate skipped"
  exit 0
fi
old=$(git show "$last^:$file" | jq -er .seq)

if [ "$new" -le "$old" ]; then
  echo "seq $new does not increase over the previous manifest ($old, before ${last:0:12})" >&2
  echo "clients reject a lower seq and an equal seq splits the view — bump it" >&2
  exit 1
fi
echo "seq $new increases over the previous manifest ($old)"
