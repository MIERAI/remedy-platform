#!/bin/bash
# One batch of the zoo queue, ON A ZOO MACHINE, detached. Everything arrives in $B/env (no secret in it).
#   1. zoo.env: model settings of the arm (zoo.env is sourced by zoo.sh and overrides the environment, so the keys are
#      replaced there); the key is read from its private file into OPENAI_API_KEY and never written anywhere
#   2. gitops history back to the baseline tag (a batch must not start on the commits of the last one), ledger restored
#   3. the scenarios, in chunks (a chunk = as many as lanes); between chunks the stop marker and the hold file are honored
# Files in $B: rc (written last), pid, log, meta, chunks.txt, outage.txt, unrun.txt, cNNN/ (a zoo results dir each)
set -u
B=$1
. "$B/env"
eval "${ZQ_PRELUDE:-:}"
. "$B/common.sh"
W=$(x "$ZQ_WORK"); REPO=$(x "$ZQ_REPO"); HOLD=${ZOO_HOLD_FILE:-$HOME/.zoo-hold}
echo $$ > "$B/pid"
log() { echo "$(date '+%F %T') $*" >> "$B/log"; }
finish() { [ -f "$B/zoo.env.orig" ] && cp "$B/zoo.env.orig" "$W/zoo.env"; echo "$1" > "$B/rc"; exit "$1"; }
trap 'log "terminated"; finish 143' TERM INT
export REMEDY_ZOO_DIR=$W
if [ -n "${ZQ_REF:-}" ]; then
  # the job's code: one detached worktree per ref below wt_dir (the engine runs one ref per machine at a time)
  WT=$(x "$ZQ_WTDIR")/$ZQ_REF; mkdir -p "$(dirname "$WT")"
  n=0; until mkdir "$WT.lock" 2>/dev/null; do n=$((n+1)); [ $n -gt 120 ] && { log "worktree lock timeout"; finish 9; }; sleep 2; done
  if ! [ -e "$WT/.git" ]; then
    git -C "$REPO" cat-file -e "$ZQ_REF^{commit}" 2>/dev/null || git -C "$REPO" fetch -q origin "$ZQ_REF" 2>/dev/null \
      || git -C "$REPO" fetch -q origin '+refs/heads/*:refs/remotes/origin/*' '+refs/pull/*/head:refs/remotes/pull/*' 2>/dev/null
    git -C "$REPO" worktree add -q --detach "$WT" "$ZQ_REF" 2>>"$B/log" || { rmdir "$WT.lock"; log "cannot create worktree for $ZQ_REF"; finish 9; }
  fi
  rmdir "$WT.lock"
  [ -z "$(git -C "$WT" status --porcelain)" ] || { log "worktree $WT is not clean"; finish 9; }
  REPO=$WT
fi
cd "$REPO" || { log "no repo $REPO"; finish 9; }
# the cluster side of the ref (2026-12-09: a rule added in a ref was never on the clusters, because only `zoo.sh up/start`
# applied them and the queue runs neither): the alert presets, the SLO rules (+ lane zoob's copy) and the zoo's
# monitoring objects of THIS ref, applied before the first scenario (idempotent; rules of other refs are left alone)
sync_cluster() {
  local K=$W/kubeconfig f fs=()
  for f in "$REPO"/deploy/alerts/*.yaml; do [ -f "$f" ] && fs+=(-f "$f"); done
  for f in podmonitor slo-rules service-red-family blackbox; do [ -f "$REPO/e2e/zoo/cluster/$f.yaml" ] && fs+=(-f "$REPO/e2e/zoo/cluster/$f.yaml"); done
  [ ${#fs[@]} -gt 0 ] || return 0
  KUBECONFIG=$K kubectl apply "${fs[@]}" >> "$B/log" 2>&1 || return 1
  # every further lane (storefront-zoob, -zooc, ...): its copy of the SLO rules
  local L
  for L in $(KUBECONFIG=$K kubectl get ns -o name 2>/dev/null | sed -n 's#^namespace/storefront-\(zoo[a-z][a-z]*\)$#\1#p'); do
    [ -f "$REPO/e2e/zoo/cluster/slo-rules.yaml" ] || break
    sed -e "s/storefront-zoo/storefront-$L/g" -e "s/name: storefront-slos/name: storefront-slos-$L/" "$REPO/e2e/zoo/cluster/slo-rules.yaml" \
      | KUBECONFIG=$K kubectl apply -f - >> "$B/log" 2>&1 || return 1
  done
}
sync_cluster || { log "rule sync failed once: healing the cluster and trying again"; heal_cluster "$W" >> "$B/log" 2>&1; sync_cluster; } || { log "cannot apply the ref's alert / SLO rules to the cluster"; finish 9; }
log "cluster synced to the ref's alert / SLO rules"
# >>> clean_env
# The machine's zoo.env keeps only the cluster's own settings between tasks (2026-12-12: a killed or cancelled batch never
# restored it, and the next task inherited its experiment switches: ZOO_DB_OBSERVE=off turned the default-on database
# source off for runs that never asked, ZOO_OBSERVE=10m was an old leftover). Every ZOO_* key but these is dropped here;
# the task's own switches are appended below.
clean_env() { awk '/^ZOO_/ { k = $0; sub(/=.*/, "", k); if (k == "ZOO_CLUSTER" || k == "ZOO_API_PORT" || k == "ZOO_PROM_PORT" || k == "ZOO_MEMORY" || k == "ZOO_MODEL_BACKEND" || k == "ZOO_MODEL") print; next } { print }' "$1"; }
# <<< clean_env
[ -f "$W/zoo.env" ] && clean_env "$W/zoo.env" > "$B/zoo.env.orig"
KEYS='ZOO_MODEL_BACKEND|ZOO_MODEL|OLLAMA_URL|OPENAI_URL|OPENAI_MAX_TOKENS|OPENAI_REASONING_EFFORT|OPENAI_API_KEY|ZOO_CONFIG|ZOO_NO_MODEL|ZOO_SET|ZOO_OUT|ZOO_LANES'
if [ -n "${ZQ_ENV_KEYS:-}" ]; then KEYS="$KEYS|$ZQ_ENV_KEYS"; fi
{ [ -f "$B/zoo.env.orig" ] && grep -vE "^($KEYS)=" "$B/zoo.env.orig"; } > "$B/zoo.env.new" || true
if [ "$ZQ_ARM" = none ]; then
  # the no-model config is the ref's own zoo config without its ai: section (2026-12-09: a config made by hand from an
  # older ref made remedy refuse to start, every scenario "undetected"); nomodel_config is only the fallback
  NM=$B/remedy.zoo.nomodel.yaml
  if [ -f "$REPO/e2e/zoo/remedy.zoo.yaml" ]; then
    awk '/^ai:/{skip=1;next} skip && /^[^ \t#]/{skip=0} !skip' "$REPO/e2e/zoo/remedy.zoo.yaml" > "$NM"
  elif [ -n "${ZQ_NOMODEL_CONFIG:-}" ] && [ -f "$(x "$ZQ_NOMODEL_CONFIG")" ]; then cp "$(x "$ZQ_NOMODEL_CONFIG")" "$NM"
  else log "no nomodel config"; finish 9; fi
  grep -q '^ai:' "$NM" && { log "nomodel config still has ai:"; finish 9; }
  printf 'ZOO_MODEL_BACKEND=ollama\nOLLAMA_URL=http://127.0.0.1:1\nZOO_MODEL=none\nZOO_CONFIG=%s\n' "$NM" >> "$B/zoo.env.new"
else
  printf 'ZOO_MODEL_BACKEND=%s\nOPENAI_URL=%s\nZOO_MODEL=%s\n' "$ZQ_BACKEND" "$ZQ_URL" "$ZQ_MODEL" >> "$B/zoo.env.new"
  [ -n "${ZQ_EFFORT:-}" ] && echo "OPENAI_REASONING_EFFORT=$ZQ_EFFORT" >> "$B/zoo.env.new"
  [ -n "${ZQ_MAXTOK:-}" ] && echo "OPENAI_MAX_TOKENS=$ZQ_MAXTOK" >> "$B/zoo.env.new"
  KF=$(x "$ZQ_KEYFILE")
  [ -f "$KF" ] || { log "no key file on this machine"; finish 9; }
  set -a; . "$KF"; set +a
  eval "export OPENAI_API_KEY=\${$ZQ_KEYVAR:-}"
  [ -n "$OPENAI_API_KEY" ] || { log "key variable empty"; finish 9; }
fi
if [ -n "${ZQ_ENV_LINES:-}" ]; then printf '%s\n' "$ZQ_ENV_LINES" >> "$B/zoo.env.new"; fi
# knowledge loop (2026-12-16): a runner of the job's ref that does not know the knobs would ignore them silently
if [ -n "${ZQ_KNOWLEDGEDIR:-}" ] || printf '%s' "${ZQ_ENV_KEYS:-}" | grep -qE 'ZOO_KNOWLEDGE_|ZOO_LEDGER_(LABEL|EXPORT)'; then
  [ -f "$REPO/e2e/zoo/runner/knowledgeknobs.go" ] || { log "the runner of this ref has no knowledge knobs (knowledgeknobs.go)"; finish 9; }
fi
# gate cold start (2026-12-17): a runner of the job's ref that does not know the knobs would ignore them silently
if printf '%s' "${ZQ_ENV_KEYS:-}" | grep -qE 'ZOO_GATE_COLDSTART|ZOO_COLDSTART_MERGER|ZOO_LEDGER_SEED'; then
  [ -f "$REPO/e2e/zoo/runner/coldstartknobs.go" ] || { log "the runner of this ref has no cold-start knobs (coldstartknobs.go)"; finish 9; }
fi
# the merger's answer key (2026-12-17): an older runner would judge by the category name and ignore the key
if printf '%s' "${ZQ_ENV_KEYS:-}" | grep -qE 'ZOO_COLDSTART_KEY'; then
  grep -q ZOO_COLDSTART_KEY "$REPO/e2e/zoo/runner/coldstartknobs.go" 2>/dev/null || { log "the runner of this ref has no merger answer key (ZOO_COLDSTART_KEY)"; finish 9; }
fi
# the careful merger's error rate (2026-12-17): an older runner would ignore it and merge infallibly
if printf '%s' "${ZQ_ENV_KEYS:-}" | grep -qE 'ZOO_COLDSTART_MERGER_(ERROR|SEED)'; then
  grep -q ZOO_COLDSTART_MERGER_ERROR "$REPO/e2e/zoo/runner/coldstartknobs.go" 2>/dev/null || { log "the runner of this ref has no merger error rate (ZOO_COLDSTART_MERGER_ERROR)"; finish 9; }
fi
if [ -n "${ZQ_KNOWLEDGEDIR:-}" ]; then echo "ZOO_KNOWLEDGE_DIR=$(x "$ZQ_KNOWLEDGEDIR")" >> "$B/zoo.env.new"; fi
cp "$B/zoo.env.new" "$W/zoo.env"
G=$W/gitops
git -C "$G" checkout -q -f main && git -C "$G" reset -q --hard "$ZQ_TAG" && git -C "$G" clean -qfd || { log "gitops reset failed"; finish 9; }
for b in $(git -C "$G" for-each-ref --format='%(refname:short)' refs/heads/remedy); do git -C "$G" branch -q -D "$b"; done
prune_pr_meta "$G" "$B/pr-meta-removed.txt"   # stale PR metadata of the branches just deleted (not touched while a scenario runs: batch start)
if [ -n "${ZQ_LEDGER_BASE:-}" ]; then
  [ -d "$W/$ZQ_LEDGER_BASE" ] || { log "ledger base $ZQ_LEDGER_BASE missing"; finish 9; }
  rm -rf "$W/ledger" && cp -R "$W/$ZQ_LEDGER_BASE" "$W/ledger"
fi
echo "gitops=$(git -C "$G" rev-parse --short HEAD)/$(git -C "$G" rev-list --count HEAD)c ref=${ZQ_REF:-machine-repo} code=$(git rev-parse HEAD) key=$([ "$ZQ_ARM" = none ] && echo none || echo set)" > "$B/meta"
if [ -n "${ZQ_SETDIR:-}" ]; then
  ZSET=$(python3 -c 'import os,sys; print(os.path.relpath(sys.argv[1], sys.argv[2]))' "$(x "$ZQ_SETDIR")" "$REPO/e2e/zoo/scenarios")
else ZSET=$ZQ_SET; fi
: > "$B/chunks.txt"; : > "$B/outage.txt"; : > "$B/unrun.txt"
# shellcheck disable=SC2086
set -- $ZQ_IDS
n=0; rc=0
FEED=0
# lane-level dispatch: a runner that honors the stop / hold / unrun files (ZOO_STOP_FILE) gets every scenario in one
# run, its lanes take the next one as soon as they are free; an older runner gets lanes-sized chunks as before
if grep -q ZOO_STOP_FILE "$REPO/e2e/zoo/runner/main.go" 2>/dev/null; then
  ZQ_CHUNK=$#; export ZOO_STOP_FILE=$B/stop ZOO_UNRUN_FILE=$B/unrun.txt ZOO_HOLD_WAIT_FILE=$HOLD
  log "one run for all $# scenario(s): lanes take the next as they free up"
  # lane-level pull (2026-12-09): a runner that reads ZOO_FEED_FILE keeps its idle lanes waiting for the scenario ids the
  # controller appends to $B/feed (other tasks of the same job, reruns) and reports idle lanes in $B/idle; the run ends
  # on a line END. The hold file is then recorded as on/off times (holds.txt) and the controller flags only the
  # scenarios that overlap it; outage lines are counted per scenario by collect.sh, as soon as a result is there.
  if grep -q ZOO_FEED_FILE "$REPO/e2e/zoo/runner/main.go" 2>/dev/null; then
    FEED=1; : > "$B/feed"; : > "$B/holds.txt"
    export ZOO_FEED_FILE=$B/feed ZOO_IDLE_FILE=$B/idle ZOO_FEED_IDLE_TIMEOUT=${ZQ_FEED_IDLE_S:-180}s
    log "feed: idle lanes take what the controller appends to $B/feed"
  fi
fi
while [ $# -gt 0 ]; do
  if [ -f "$B/stop" ]; then log "stop marker: $# scenario(s) not started"; printf '%s\n' "$@" >> "$B/unrun.txt"; break; fi
  waited=0; while [ -f "$HOLD" ] && [ ! -f "$B/stop" ]; do [ $waited = 0 ] && log "hold file present: waiting"; waited=1; sleep 30; done
  [ -f "$B/stop" ] && continue
  n=$((n+1)); c=$(printf 'c%03d' $n); ids=()
  while [ ${#ids[@]} -lt "${ZQ_CHUNK:-1}" ] && [ $# -gt 0 ]; do ids+=("$1"); shift; done
  log "chunk $c: ${ids[*]}"
  ZOO_LOCK_TIMEOUT=600 ZOO_LANES=${ZQ_LANES:-1} ZOO_SET=$ZSET ZOO_OUT=$B/$c "$REPO/e2e/zoo/zoo.sh" run "${ids[@]}" > "$B/$c.log" 2>&1 &
  zp=$!; held=0; hon=0
  while kill -0 $zp 2>/dev/null; do
    if [ -f "$HOLD" ]; then held=1; [ $hon = 0 ] && echo "on $(date +%s)" >> "$B/holds.txt"; hon=1
    elif [ $hon = 1 ]; then echo "off $(date +%s)" >> "$B/holds.txt"; hon=0; fi
    sleep 10
  done
  [ $FEED = 1 ] && held=0   # per scenario from holds.txt instead of the whole run
  wait $zp; crc=$?
  [ $crc -ne 0 ] && rc=$crc
  echo "$c rc=$crc hold=$held ids=$(IFS=,; echo "${ids[*]}")" >> "$B/chunks.txt"
  if [ "${ZQ_CHECK_OUTAGE:-0}" = 1 ] && [ $FEED = 0 ]; then
    for s in "${ids[@]}"; do echo "$s $(cat "$B/$c/$s"/*.log 2>/dev/null | grep -c -E "$ZQ_OUTAGE_RE")" >> "$B/outage.txt"; done
  fi
done
log "batch end rc=$rc"
finish 0
