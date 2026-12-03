#!/usr/bin/env bash
# install.sh [--remove]: the zoo's scheduled-eval LaunchAgent (local.remedy-zoo-nightly, a check every 30 minutes) for this user. The agent runs
# $W/src/e2e/zoo/nightly.sh — a worktree of main that nightly.sh itself keeps at main — so the script it starts is
# always main's. Verify: launchctl print gui/$(id -u)/local.remedy-zoo-nightly; dry run: touch $W/nightly/DRY_RUN &&
# launchctl kickstart gui/$(id -u)/local.remedy-zoo-nightly.
set -euo pipefail
W=${REMEDY_ZOO_DIR:-$HOME/remedy-zoo}
MAIN=${REMEDY_REPO:-$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)}   # this checkout (default)
LABEL=local.remedy-zoo-nightly
DST=$HOME/Library/LaunchAgents/$LABEL.plist
SRC=$W/src
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
launchctl bootout "gui/$(id -u)/$LABEL" 2>/dev/null || true
if [ "${1:-}" = --remove ]; then rm -f "$DST"; echo "removed $LABEL"; exit 0; fi
mkdir -p "$W/nightly"
[ -e "$SRC/.git" ] || git -C "$MAIN" worktree add -q --detach "$SRC" main
git -C "$SRC" checkout -q --detach main
sed -e "s|@@SRC@@|$SRC|g" -e "s|@@HOME@@|$HOME|g" -e "s|@@W@@|$W|g" "$here/$LABEL.plist" > "$DST"
plutil -lint "$DST" >/dev/null
launchctl bootstrap "gui/$(id -u)" "$DST"
echo "installed $LABEL → $DST (checks every 30 minutes: $SRC/e2e/zoo/nightly.sh starts a full eval when the zoo is idle and main is unevaluated or the last eval is >24h old)"
