#!/usr/bin/env bash
# nightly.sh: the fault zoo's nightly run (LaunchAgent local.remedy-zoo-nightly, e2e/zoo/launchd/). README「每晚」.
#
#   run-1 (12 scenarios) → regression replay (zoo/replay/regression, n=1) → heldout (ITBench-based held-out set) →
#   run-2 → run-3, two lanes, the local model only ($ZOO_MODEL); then the stability table, and — when the data
#   directory is a git repo — a local commit of zoo/<date>/, the regression fixtures (live misses are added to them)
#   and the regression replay's results (never pushed).
#
# Settings: the environment or $W/zoo.env (same file as zoo.sh): OLLAMA_URL, ZOO_MODEL, REMEDY_DATA_REPO, and
#   NIGHTLY_WAIT_FOR=<pgrep -f pattern>   another job that shares the model's GPU: wait until it ends (give up at 03:00)
#
# Guards: one run at a time (lockf, macOS / FreeBSD; flock elsewhere); starts only between 01:00 and 05:00 (a machine
# that slept through the slot does not start it in the day); no scenario starts after 08:00 (ZOO_DEADLINE). A failure
# leaves the cluster as it is and writes FAILED.md into the day's directory.
#
#   NIGHTLY_DRY_RUN=1 / --dry-run / file $W/nightly/DRY_RUN   check everything, print the plan, run nothing
#   NIGHTLY_FORCE=1      ignore the start window (manual runs)
#   NIGHTLY_ROUNDS=3     rounds of the main set
#   NIGHTLY_ESCALATE=1   use remedy.zoo.escalate.yaml (escalates to a CLOUD model via the claude CLI, hard cap $2 per
#                        UTC day: ai.escalate.budget_per_day)
set -u
W=${REMEDY_ZOO_DIR:-$HOME/remedy-zoo}
export REMEDY_ZOO_DIR=$W
# shellcheck disable=SC1091
if [ -f "$W/zoo.env" ]; then set -a; . "$W/zoo.env"; set +a; fi
LOGDIR=$W/nightly
mkdir -p "$LOGDIR"
if [ -z "${NIGHTLY_LOCKED:-}" ]; then
  # one at a time: the lock fails at once when another nightly holds it
  if [ -x /usr/bin/lockf ]; then NIGHTLY_LOCKED=1 exec /usr/bin/lockf -s -t 0 "$LOGDIR/nightly.lock" "$0" "$@"; fi
  if command -v flock >/dev/null 2>&1; then NIGHTLY_LOCKED=1 exec flock -n "$LOGDIR/nightly.lock" "$0" "$@"; fi
fi
MAIN=${REMEDY_REPO:-$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && git rev-parse --path-format=absolute --git-common-dir | sed 's|/\.git$||')}   # the repo; the run uses its main branch
SRC=$W/src                                                # a worktree of main, only for the nightly
DATA=${REMEDY_DATA_REPO:-$W/results}
DAY=$(date +%Y-%m-%d)
OUT=$DATA/zoo/$DAY
REG=$DATA/zoo/replay/regression
REG_LABEL=nightly-$DAY-regression
ROUNDS=${NIGHTLY_ROUNDS:-3}
export OLLAMA_URL=${OLLAMA_URL:-http://127.0.0.1:11434} ZOO_MODEL=${ZOO_MODEL:-qwen3:8b}
export ZOO_LANES=${ZOO_LANES:-2} ZOO_DEADLINE=${ZOO_DEADLINE:-08:00}
DRY=${NIGHTLY_DRY_RUN:-}
[ "${1:-}" = --dry-run ] && DRY=1
[ -f "$LOGDIR/DRY_RUN" ] && { DRY=1; rm -f "$LOGDIR/DRY_RUN"; }

log() { echo "[nightly $(date +%H:%M:%S)] $*"; }
fail() {
  log "FAILED: $*"
  if [ -z "$DRY" ]; then
    mkdir -p "$OUT"
    { echo "# 故障动物园夜间运行失败 $(date '+%Y-%m-%d %H:%M')"; echo; echo "- 步骤: $*"; echo "- remedy: $(git -C "$SRC" log -1 --format=%h 2>/dev/null)";
      echo "- 集群保持原样(没有 stop / down), 日志: $LOGDIR/$DAY.log"; echo; echo '```'; tail -n 40 "$LOGDIR/$DAY.log" 2>/dev/null; echo '```'; } > "$OUT/FAILED.md"
  fi
  FAILED=1
}
FAILED=

hour=$((10#$(date +%H)))
if [ -z "$DRY" ] && [ -z "${NIGHTLY_FORCE:-}" ] && { [ "$hour" -lt 1 ] || [ "$hour" -ge 5 ]; }; then
  log "outside the start window 01:00-05:00 (now $(date +%H:%M)): not starting"
  exit 0
fi
exec > >(tee -a "$LOGDIR/$DAY.log") 2>&1
log "start (dry=${DRY:-0}, rounds $ROUNDS, lanes $ZOO_LANES, deadline $ZOO_DEADLINE, escalate ${NIGHTLY_ESCALATE:-0})"

# another job that shares the model's GPU (NIGHTLY_WAIT_FOR): let it finish
until [ -z "${NIGHTLY_WAIT_FOR:-}" ] || ! pgrep -f "$NIGHTLY_WAIT_FOR" >/dev/null; do
  if [ -n "$DRY" ]; then log "'$NIGHTLY_WAIT_FOR' is running (a real run would wait until it ends, at most until 03:00)"; break; fi
  if [ "$((10#$(date +%H)))" -ge 3 ]; then log "'$NIGHTLY_WAIT_FOR' still running at 03:00: skipping tonight"; exit 0; fi
  sleep 60
done

# the code: main, in its own worktree
if [ ! -d "$SRC/.git" ] && [ ! -f "$SRC/.git" ]; then
  git -C "$MAIN" worktree add -q --detach "$SRC" main || { fail "worktree $SRC"; exit 1; }
fi
git -C "$SRC" checkout -q --detach main 2>/dev/null || git -C "$SRC" checkout -q --detach "$(git -C "$MAIN" rev-parse main)" || { fail "checkout main in $SRC"; exit 1; }
ZOO=$SRC/e2e/zoo
[ -n "${NIGHTLY_ESCALATE:-}" ] && export ZOO_CONFIG=$ZOO/remedy.zoo.escalate.yaml
log "remedy $(git -C "$SRC" log -1 --format='%h %s')"

# prerequisites: the cluster, both lanes, the model
k3d cluster list 2>/dev/null | grep -q '^remedy-zoo ' || { fail "no k3d cluster remedy-zoo (zoo.sh up)"; exit 1; }
KUBECONFIG=$W/kubeconfig kubectl get ns storefront-zoob >/dev/null 2>&1 || log "lane zoob missing: zoo.sh lanes will add it"
curl -sf -m 10 "$OLLAMA_URL/api/tags" | grep -qF "\"$ZOO_MODEL\"" || { fail "Ollama ($OLLAMA_URL) not reachable or no $ZOO_MODEL"; exit 1; }

plan=("run-1:main")
plan+=("regression:replay")
plan+=("heldout:heldout")
for i in $(seq 2 "$ROUNDS"); do plan+=("run-$i:main"); done
log "plan: ${plan[*]} → $OUT"
if [ -n "$DRY" ]; then
  log "dry run: everything checked, nothing run"
  exit 0
fi

"$ZOO/zoo.sh" start || { fail "zoo.sh start"; exit 1; }
if [ "$ZOO_LANES" -gt 1 ]; then "$ZOO/zoo.sh" lanes || { fail "zoo.sh lanes"; exit 1; }; fi
mkdir -p "$OUT"
for p in "${plan[@]}"; do
  name=${p%%:*} set=${p##*:}
  log "== $name ($set)"
  if [ "$set" = replay ]; then
    # the regression fixtures (design §6.10): each once, scored ones only; no job starts after 07:00
    if ls "$REG"/*.json >/dev/null 2>&1; then
      "$W/bin/remedy" regress check "$REG" || log "regression fixtures: check failed (see above)"
      ZOO_REPLAY_OUT=$DATA/zoo/replay/results "$ZOO/zoo.sh" replay --regression -n 1 -label "$REG_LABEL" -replay-deadline 07:00 \
        > "$LOGDIR/$DAY-regression.log" 2>&1 || log "regression replay failed (exit $?), see $LOGDIR/$DAY-regression.log"
      grep -m1 -E '得分|スコア|Score' "$DATA/zoo/replay/results/$REG_LABEL/summary.md" 2>/dev/null | sed 's/^/[nightly] regression /'
    else
      log "no regression fixtures in $REG"
    fi
    continue
  fi
  ZOO_SET=$set ZOO_OUT=$OUT/$name "$ZOO/zoo.sh" run || { fail "zoo.sh run $name (exit $?)"; break; }
  if [ "$(date +%H%M)" -ge "$(echo "$ZOO_DEADLINE" | tr -d :)" ] && [ "$(date +%H)" -lt 12 ]; then log "deadline $ZOO_DEADLINE reached"; break; fi
done

runs=()
for d in "$OUT"/run-*; do [ -f "$d/results.json" ] && runs+=("$d"); done
if [ "${#runs[@]}" -gt 1 ]; then
  "$W/bin/zoo-runner" -compare "$OUT/stability.md" "${runs[@]}" || log "compare failed"
fi
cp "$LOGDIR/$DAY.log" "$OUT/nightly.log" 2>/dev/null
paths=("zoo/$DAY" zoo/ledger.bundle)
[ -d "$REG" ] && paths+=(zoo/replay/regression)
[ -d "$DATA/zoo/replay/results/$REG_LABEL" ] && paths+=("zoo/replay/results/$REG_LABEL")
# the commit identity: NIGHTLY_GIT_NAME / NIGHTLY_GIT_EMAIL (zoo.env), else a neutral one; NIGHTLY_GIT_TRAILER is
# appended to the message when set
msg="zoo: nightly $DAY$([ -n "$FAILED" ] && echo ' (failed, see FAILED.md)')

remedy $(git -C "$SRC" log -1 --format=%h), $(for d in ${runs[@]+"${runs[@]}"}; do printf '%s ' "$(basename "$d")"; done)$([ -f "$OUT/heldout/results.json" ] && echo heldout)${NIGHTLY_GIT_TRAILER:+

$NIGHTLY_GIT_TRAILER}"
git -C "$DATA" rev-parse --git-dir >/dev/null 2>&1 &&
  git -C "$DATA" add -- "${paths[@]}" &&
  git -C "$DATA" -c user.name="${NIGHTLY_GIT_NAME:-zoo nightly}" -c user.email="${NIGHTLY_GIT_EMAIL:-zoo@localhost}" commit -q -m "$msg" -- "${paths[@]}" &&
  log "committed zoo/$DAY in $DATA (local only, not pushed)"
log "done$([ -n "$FAILED" ] && echo ' (with a failure)')"
[ -z "$FAILED" ]
