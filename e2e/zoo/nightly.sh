#!/usr/bin/env bash
# nightly.sh: the fault zoo's full eval "when idle" (LaunchAgent local.remedy-zoo-nightly, e2e/zoo/launchd/: a check
# every 30 minutes). README「定期评测」.
#
#   run-1 (12 scenarios) → regression replay (zoo/replay/regression, n=1) → heldout (ITBench-based held-out set) →
#   run-2 → run-3, two lanes, the local model only ($ZOO_MODEL); then the stability table, and — when the data
#   directory is a git repo — a local commit of the run's directory, the regression fixtures (live misses are added to
#   them) and the regression replay's results (never pushed).
#
# When: each check starts a full eval only if the zoo lock is free (nobody — person, agent or another eval — is using
# the cluster) AND (main has a commit that was not evaluated yet OR the last full eval ended more than 24h ago);
# otherwise it exits at once. No time-of-day window: the model is small and resident, the GPU serves it next to other
# jobs. The eval holds the zoo lock (zoo.sh) for its whole run; zoo.sh commands inside it run under that lock.
#
# Settings: the environment or $W/zoo.env (same file as zoo.sh): OLLAMA_URL, ZOO_MODEL, REMEDY_DATA_REPO.
#   NIGHTLY_MAX_AGE=86400   seconds after which an unchanged main is evaluated again
#
# Records: every run writes run.json (model, commit, start, end, status, trigger) into its directory: zoo/<date>/, or
# zoo/<date>/eval-<HHMM>/ when that day already has a run; $W/nightly/last-eval holds the last run's commit and end.
# A failure leaves the cluster as it is and writes FAILED.md into the run's directory (and counts as evaluated: the
# next try of the same commit is 24h later, not every 30 minutes).
#
#   NIGHTLY_DRY_RUN=1 / --dry-run / file $W/nightly/DRY_RUN   check everything, print the plan, run nothing
#   NIGHTLY_FORCE=1      run even if main was evaluated recently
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
if [ -z "${ZOO_LOCK_HELD:-}" ]; then
  # the zoo lock (zoo.sh), not waited for: busy = somebody uses the cluster, the next check tries again
  export ZOO_LOCK_HELD=1
  if [ -x /usr/bin/lockf ]; then /usr/bin/lockf -s -k -t 0 "$W/zoo.lock" "$0" "$@"; rc=$?; [ "$rc" = 75 ] && rc=0; exit "$rc"; fi
  if command -v flock >/dev/null 2>&1; then flock -n -E 75 "$W/zoo.lock" "$0" "$@"; rc=$?; [ "$rc" = 75 ] && rc=0; exit "$rc"; fi
fi
MAIN=${REMEDY_REPO:-$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && git rev-parse --path-format=absolute --git-common-dir | sed 's|/\.git$||')}   # the repo; the run uses its main branch
SRC=$W/src                                                # a worktree of main, only for the nightly
DATA=${REMEDY_DATA_REPO:-$W/results}
DAY=$(date +%Y-%m-%d)
STAMP=$(date +%H%M)
OUT=$DATA/zoo/$DAY
if [ -e "$OUT/run-1" ] || [ -e "$OUT/run.json" ]; then OUT=$OUT/eval-$STAMP; fi   # the day already has a run: one directory per run
LAST=$LOGDIR/last-eval
MAX_AGE=${NIGHTLY_MAX_AGE:-86400}
REG=$DATA/zoo/replay/regression
REG_LABEL=nightly-$DAY-$STAMP-regression
ROUNDS=${NIGHTLY_ROUNDS:-3}
export OLLAMA_URL=${OLLAMA_URL:-http://127.0.0.1:11434} ZOO_MODEL=${ZOO_MODEL:-qwen3:8b}
export ZOO_LANES=${ZOO_LANES:-2}
DRY=${NIGHTLY_DRY_RUN:-}
[ "${1:-}" = --dry-run ] && DRY=1
[ -f "$LOGDIR/DRY_RUN" ] && { DRY=1; rm -f "$LOGDIR/DRY_RUN"; }

log() { echo "[nightly $(date +%H:%M:%S)] $*"; }
fail() {
  log "FAILED: $*"
  if [ -z "$DRY" ]; then
    mkdir -p "$OUT"
    { echo "# 故障动物园定期评测失败 $(date '+%Y-%m-%d %H:%M')"; echo; echo "- 步骤: $*"; echo "- remedy: $(git -C "$SRC" log -1 --format=%h 2>/dev/null), 模型: $ZOO_MODEL";
      echo "- 集群保持原样(没有 stop / down), 日志: ${LOG:-$LOGDIR}"; echo; echo '```'; tail -n 40 "${LOG:-/dev/null}" 2>/dev/null; echo '```'; } > "$OUT/FAILED.md"
  fi
  FAILED=1
}
FAILED=
# finish: the run's record (run.json: model, commit, start, end, status, trigger) and $LAST — also after a failure
finish() {
  [ -n "$DRY" ] && return 0
  mkdir -p "$OUT"
  local commit end
  commit=$(git -C "$SRC" rev-parse HEAD 2>/dev/null || echo "$head_main")
  end=$(date -u +%Y-%m-%dT%H:%M:%SZ)
  printf '{"model": "%s", "commit": "%s", "start": "%s", "end": "%s", "status": "%s", "trigger": "%s"}\n' \
    "$ZOO_MODEL" "$commit" "$START" "$end" "$([ -n "$FAILED" ] && echo failed || echo ok)" "$why" > "$OUT/run.json"
  echo "$commit $(date +%s)" > "$LAST"
  cp "$LOG" "$OUT/nightly.log" 2>/dev/null || true
  rel=${OUT#"$DATA"/}
  paths=("$rel" zoo/ledger.bundle)
}

# due? main not evaluated yet, or the last eval older than MAX_AGE
head_main=$(git -C "$MAIN" rev-parse main 2>/dev/null)
last_commit= last_end=0
if [ -f "$LAST" ]; then read -r last_commit last_end < "$LAST"; fi
now=$(date +%s)
why=
if [ "$head_main" != "$last_commit" ]; then why="main ${head_main:0:7} not evaluated yet (last: ${last_commit:0:7})"
elif [ $((now - ${last_end:-0})) -gt "$MAX_AGE" ]; then why="last eval ended $(( (now - last_end) / 3600 ))h ago"
elif [ -n "${NIGHTLY_FORCE:-}" ]; then why="forced"
fi
if [ -z "$why" ]; then
  if [ -n "$DRY" ]; then log "not due: main ${head_main:0:7} evaluated $(( (now - last_end) / 60 ))m ago"; fi
  exit 0
fi
LOG=$LOGDIR/$DAY-$STAMP.log
exec > >(tee -a "$LOG") 2>&1
log "start: $why (dry=${DRY:-0}, rounds $ROUNDS, lanes $ZOO_LANES, model $ZOO_MODEL, escalate ${NIGHTLY_ESCALATE:-0})"
START=$(date -u +%Y-%m-%dT%H:%M:%SZ)

# the code: main, in its own worktree
if [ ! -d "$SRC/.git" ] && [ ! -f "$SRC/.git" ]; then
  git -C "$MAIN" worktree add -q --detach "$SRC" main || { log "not ready: worktree $SRC (next check retries)"; exit 0; }
fi
git -C "$SRC" checkout -q --detach main 2>/dev/null || git -C "$SRC" checkout -q --detach "$(git -C "$MAIN" rev-parse main)" || { log "not ready: checkout main in $SRC (next check retries)"; exit 0; }
ZOO=$SRC/e2e/zoo
[ -n "${NIGHTLY_ESCALATE:-}" ] && export ZOO_CONFIG=$ZOO/remedy.zoo.escalate.yaml
log "remedy $(git -C "$SRC" log -1 --format='%h %s')"

# prerequisites: the cluster, both lanes, the model
k3d cluster list 2>/dev/null | grep -q "^${ZOO_CLUSTER:-remedy-zoo} " || { log "not ready: no k3d cluster ${ZOO_CLUSTER:-remedy-zoo} (zoo.sh up); next check retries"; exit 0; }
KUBECONFIG=$W/kubeconfig kubectl get ns storefront-zoob >/dev/null 2>&1 || log "lane zoob missing: zoo.sh lanes will add it"
case "${ZOO_MODEL_BACKEND:-ollama}" in
  openai) [ -n "${OPENAI_URL:-}" ] && curl -sf -m 10 "${OPENAI_URL%/}/health" >/dev/null || { log "not ready: OpenAI-compatible server (OPENAI_URL) not reachable; next check retries"; exit 0; } ;;
  *) curl -sf -m 10 "$OLLAMA_URL/api/tags" | grep -qF "\"$ZOO_MODEL\"" || { log "not ready: Ollama ($OLLAMA_URL) not reachable or no $ZOO_MODEL; next check retries"; exit 0; } ;;
esac

plan=("run-1:main")
plan+=("regression:replay")
plan+=("heldout:heldout")
for i in $(seq 2 "$ROUNDS"); do plan+=("run-$i:main"); done
log "plan: ${plan[*]} → $OUT"
if [ -n "$DRY" ]; then
  log "dry run: everything checked, nothing run"
  exit 0
fi

"$ZOO/zoo.sh" start || { fail "zoo.sh start"; finish; exit 1; }
if [ "$ZOO_LANES" -gt 1 ]; then "$ZOO/zoo.sh" lanes || { fail "zoo.sh lanes"; finish; exit 1; }; fi
mkdir -p "$OUT"
for p in "${plan[@]}"; do
  name=${p%%:*} set=${p##*:}
  log "== $name ($set)"
  if [ "$set" = replay ]; then
    # the regression fixtures (design §6.10): each once, scored ones only
    if ls "$REG"/*.json >/dev/null 2>&1; then
      "$W/bin/remedy" regress check "$REG" || log "regression fixtures: check failed (see above)"
      ZOO_REPLAY_OUT=$DATA/zoo/replay/results "$ZOO/zoo.sh" replay --regression -n 1 -label "$REG_LABEL" \
        > "$LOGDIR/$DAY-$STAMP-regression.log" 2>&1 || log "regression replay failed (exit $?), see $LOGDIR/$DAY-$STAMP-regression.log"
      grep -m1 -E '得分|スコア|Score' "$DATA/zoo/replay/results/$REG_LABEL/summary.md" 2>/dev/null | sed 's/^/[nightly] regression /'
    else
      log "no regression fixtures in $REG"
    fi
    continue
  fi
  ZOO_SET=$set ZOO_OUT=$OUT/$name "$ZOO/zoo.sh" run || { fail "zoo.sh run $name (exit $?)"; break; }
done

runs=()
for d in "$OUT"/run-*; do [ -f "$d/results.json" ] && runs+=("$d"); done
if [ "${#runs[@]}" -gt 1 ]; then
  "$W/bin/zoo-runner" -compare "$OUT/stability.md" "${runs[@]}" || log "compare failed"
fi
finish
[ -d "$REG" ] && paths+=(zoo/replay/regression)
[ -d "$DATA/zoo/replay/results/$REG_LABEL" ] && paths+=("zoo/replay/results/$REG_LABEL")
# the commit identity: NIGHTLY_GIT_NAME / NIGHTLY_GIT_EMAIL (zoo.env), else a neutral one; NIGHTLY_GIT_TRAILER is
# appended to the message when set
msg="zoo: eval $DAY $STAMP$([ -n "$FAILED" ] && echo ' (failed, see FAILED.md)')

remedy $(git -C "$SRC" log -1 --format=%h), model $ZOO_MODEL, $(for d in ${runs[@]+"${runs[@]}"}; do printf '%s ' "$(basename "$d")"; done)$([ -f "$OUT/heldout/results.json" ] && echo heldout)${NIGHTLY_GIT_TRAILER:+

$NIGHTLY_GIT_TRAILER}"
git -C "$DATA" rev-parse --git-dir >/dev/null 2>&1 &&
  git -C "$DATA" add -- "${paths[@]}" &&
  git -C "$DATA" -c user.name="${NIGHTLY_GIT_NAME:-zoo nightly}" -c user.email="${NIGHTLY_GIT_EMAIL:-zoo@localhost}" commit -q -m "$msg" -- "${paths[@]}" &&
  log "committed $rel in $DATA (local only, not pushed)"
log "done$([ -n "$FAILED" ] && echo ' (with a failure)')"
[ -z "$FAILED" ]
