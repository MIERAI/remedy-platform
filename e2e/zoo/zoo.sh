#!/usr/bin/env bash
# zoo.sh: the fault zoo — a fault-injection test bed on this machine that scores remedy end to end (README.md).
#   zoo.sh up                 k3d cluster remedy-zoo (memory-capped) + kube-prometheus-stack (trimmed) + Chaos Mesh +
#                             storefront v1 from the zoo's local gitops repo + SLO rules + constant load
#   zoo.sh cache              once per machine: image pull caches (docker network zoo-net), `up` then takes ~45 s instead of ~120 s
#   zoo.sh rebuild [LANE…]    delete the cluster and build it again (+ the lanes named), gitops back at its baseline;
#                             no LANE: the lanes it had, then reset to the baseline as `start` (the queue's `reset: rebuild`)
#   zoo.sh run [scenario…]    run scenarios (default: all of scenarios/), results → $DATA/zoo/<date>/ (DATA: $W/results)
#   zoo.sh replay [-n 3] [-label L] [scenario…]
#                             re-run only the post-alert pipeline from recorded fixtures (no cluster; README「回放」)
#   zoo.sh replay --regression [-n 1] [-replay-deadline HH:MM] [id…]
#                             the same over the regression fixtures ($DATA/zoo/replay/regression; pending-label ones
#                             are listed, not replayed)
#   zoo.sh regress <per-run fixture dir> [-origin TEXT] [scenario…]
#                             make labeled regression fixtures (scenario catalog + TSDB slice) from a run's fixtures
#   zoo.sh score -key KEY.tsv [flags] LABEL=DIR…
#                             score result directories against a private KEY (e2e/zoo/score; no cluster, no lock)
#   zoo.sh lanes [LANE...]    add lanes (default zoob; zooc for a third): namespace storefront-<lane>, overlay <lane> with its own base, SLO
#                             rules, load) for parallel runs: ZOO_LANES=2 zoo.sh run (idempotent)
#   zoo.sh exporter           add postgres-exporter (db_state evidence) to a zoo made before it existed: gitops base(s),
#                             baseline tag, PodMonitor (idempotent; a fresh `up` already has it)
#   zoo.sh status             pods, firing alerts
#   zoo.sh check              the clean gate on lane zoo as it is now (no reset): database vs baseline, leftover objects, alerts
#   zoo.sh stop               k3d cluster stop: frees CPU / memory, keeps images, config and Prometheus data (daytime)
#   zoo.sh start              k3d cluster start, wait until ready, reset to baseline (`run` starts it by itself)
#   zoo.sh down               delete the cluster and the docker images `up` added (the work dir is kept): only when
#                             the zoo setup changes or the disk runs low
# Nothing outside the zoo is touched: ~/.kube/config is never written (KUBECONFIG=$W/kubeconfig, explicitly), other
# docker containers / images stay, faults are injected into the cluster remedy-zoo only.
#
# Settings come from the environment or from $W/zoo.env (sourced if present; plain KEY=value lines), e.g.
#   OLLAMA_URL=http://127.0.0.1:11434   the Ollama endpoint the model command calls (default: this machine)
#   ZOO_MODEL=qwen3:8b                  the model id (default qwen3:8b)
#   ZOO_MODEL_BACKEND=ollama            ollama (default; eval/ollama-model.py, OLLAMA_URL) or openai (eval/openai-model.py for
#                                       llama-server / vLLM …: OPENAI_URL=http://host:8089, optional OPENAI_THINK,
#                                       OPENAI_MAX_TOKENS, OPENAI_TEMPERATURE, OPENAI_API_KEY; the health check is GET /health)
#   ZOO_MEMORY=8g                       memory cap of the whole cluster
#   REMEDY_DATA_REPO=$W/results         where results, replay fixtures and the zoo ledger bundle go
#   ZOO_LANGUAGE=ja                     language of reports / PRs / summaries: zh (default), ja, en
#   ZOO_CLUSTER=remedy-zoo              the k3d cluster name (another one for a second zoo on this machine, with its own
#                                       REMEDY_ZOO_DIR, ZOO_API_PORT and ZOO_PROM_PORT)
#   ZOO_LOCK_TIMEOUT=7200               seconds to wait for the zoo lock (below), then exit 75
#
# The zoo lock: every command that changes the cluster (up, run, start, stop, lanes, down) holds one lock,
# $W/zoo.lock, for its whole run — people, agents and the scheduled eval (nightly.sh) alike, so two of them never inject
# into the same cluster at once. A busy lock is waited for (ZOO_LOCK_TIMEOUT), then the command exits 75 (EX_TEMPFAIL).
# A caller that already holds it (ZOO_LOCK_HELD=1, e.g. the eval) runs its zoo.sh commands inside it. replay / regress /
# status do not touch the cluster and take no lock.
set -euo pipefail
ZOO=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
REPO=$(cd "$ZOO/../.." && pwd)
W=${REMEDY_ZOO_DIR:-$HOME/remedy-zoo}
# shellcheck disable=SC1091
if [ -f "$W/zoo.env" ]; then set -a; . "$W/zoo.env"; set +a; fi
CLUSTER=${ZOO_CLUSTER:-remedy-zoo}              # a second zoo on the same machine: another name, REMEDY_ZOO_DIR, ZOO_API_PORT, ZOO_PROM_PORT
MEMORY=${ZOO_MEMORY:-8g}                       # the whole cluster (k3d --servers-memory)
K3S_IMAGE=${K3S_IMAGE:-rancher/k3s:v1.35.5-k3s1}
# charts straight from their repositories (no `helm repo add` needed); set *_REPO= to use a local repo alias in *_CHART
KPS_CHART=${KPS_CHART:-kube-prometheus-stack}; KPS_VERSION=${KPS_VERSION:-93.9.0}
KPS_REPO=${KPS_REPO-https://prometheus-community.github.io/helm-charts}
CHAOS_CHART=${CHAOS_CHART:-chaos-mesh}; CHAOS_VERSION=${CHAOS_VERSION:-2.8.8}
CHAOS_REPO=${CHAOS_REPO-https://charts.chaos-mesh.org}
STOREFRONT_URL=${STOREFRONT_URL:-https://github.com/MIERAI/storefront.git}
# storefront v1 (web → api → Postgres + worker): the last commit that has services/api (v2 replaced it). Pinned so the
# zoo builds the same system every time; the scenarios and e2e/zoo/gitops are written for it.
STOREFRONT_REF=${STOREFRONT_REF:-8605363331382b318e98054c39db90029e2f6dae}
PG_IMAGE=postgres:16-alpine; JOB_IMAGE=alpine:3.20
DATA=${REMEDY_DATA_REPO:-$W/results}
export OLLAMA_URL=${OLLAMA_URL:-http://127.0.0.1:11434}
export ZOO_MODEL=${ZOO_MODEL:-qwen3:8b}
export ZOO_MODEL_BACKEND=${ZOO_MODEL_BACKEND:-ollama}
REG=${ZOO_REGRESSION:-$DATA/zoo/replay/regression}   # regression fixtures (design §6.10)
API_PORT=${ZOO_API_PORT:-16550}
PROM_PORT=${ZOO_PROM_PORT:-19190}
export KUBECONFIG=$W/kubeconfig
export GOCACHE=${GOCACHE:-$W/gocache}
NS=storefront-zoo

log() { printf '\033[1m[zoo]\033[0m %s\n' "$*" >&2; }

# zoo_lock: re-run this command under the zoo lock (see the header). Exit 75 when it stays busy.
zoo_lock() {
  [ -n "${ZOO_LOCK_HELD:-}" ] && return 0
  mkdir -p "$W"
  local t=${ZOO_LOCK_TIMEOUT:-7200}
  log "zoo lock $W/zoo.lock (waiting up to ${t}s if busy)"
  export ZOO_LOCK_HELD=1
  if [ -x /usr/bin/lockf ]; then exec /usr/bin/lockf -k -t "$t" "$W/zoo.lock" "$0" "$@"; fi      # exits 75 on timeout
  if command -v flock >/dev/null 2>&1; then exec flock -w "$t" -E 75 "$W/zoo.lock" "$0" "$@"; fi
  log "no lockf / flock: running without the zoo lock"
}
# model_ready: does the model endpoint answer (and, for Ollama, have ZOO_MODEL)? Prints why not on stderr.
model_ready() {
  case "$ZOO_MODEL_BACKEND" in
    ollama) curl -sf -m 10 "$OLLAMA_URL/api/tags" | grep -qF "\"$ZOO_MODEL\"" || { echo "$OLLAMA_URL does not answer or has no model $ZOO_MODEL (ollama pull $ZOO_MODEL)" >&2; return 1; } ;;
    openai) [ -n "${OPENAI_URL:-}" ] || { echo "ZOO_MODEL_BACKEND=openai needs OPENAI_URL" >&2; return 1; }
            curl -sf -m 10 "${OPENAI_URL%/}/health" >/dev/null || { echo "${OPENAI_URL%/}/health does not answer" >&2; return 1; } ;;
    *) echo "ZOO_MODEL_BACKEND=$ZOO_MODEL_BACKEND: want ollama or openai" >&2; return 1 ;;
  esac
}
# keep the machine awake during long runs where that is possible (macOS caffeinate); elsewhere run as is
awake() { if command -v caffeinate >/dev/null 2>&1; then caffeinate -i "$@"; else "$@"; fi; }
need() {
  local m=() c
  for c in "$@"; do command -v "$c" >/dev/null 2>&1 || m+=("$c"); done
  [ "${#m[@]}" -eq 0 ] || { log "missing: ${m[*]} (README: prerequisites)"; exit 1; }
}
arch() { case "$(docker info --format '{{.Architecture}}')" in aarch64|arm64) echo arm64 ;; *) echo amd64 ;; esac; }
tag() { git -C "$W/storefront" rev-parse --short=7 HEAD; }
running() { [ "$(docker inspect -f '{{.State.Running}}' "k3d-$CLUSTER-server-0" 2>/dev/null)" = true ]; }
exists() { k3d cluster list -o json 2>/dev/null | python3 -c 'import json,sys; sys.exit(0 if any(c["name"]==sys.argv[1] for c in json.load(sys.stdin)) else 1)' "$CLUSTER"; }

# images: storefront web/api/worker (+ api "-bad": the same program with a fault switch baked in), the load generator.
# Static Go binaries cross-built here, FROM scratch: no registry, no base image to pull.
build_images_local() {
  [ -d "$W/storefront/.git" ] || git clone -q "$STOREFRONT_URL" "$W/storefront"
  [ "$(git -C "$W/storefront" rev-parse HEAD)" = "$STOREFRONT_REF" ] || { git -C "$W/storefront" fetch -q origin && git -C "$W/storefront" checkout -q --detach "$STOREFRONT_REF"; }
  local t a; t=$(tag); a=$(arch)
  if [ -z "${ZOO_REBUILD_IMAGES:-}" ] && docker image inspect remedy-zoo/storefront-web:$t remedy-zoo/storefront-api:$t remedy-zoo/storefront-api:$t-bad remedy-zoo/storefront-worker:$t remedy-zoo/loadgen:$t >/dev/null 2>&1; then log "images cached ($t)"; return 0; fi
  log "building storefront $t + loadgen (linux/$a)"
  for s in web api worker; do
    d=$W/img/$s; rm -rf "$d"; mkdir -p "$d"
    (cd "$W/storefront" && CGO_ENABLED=0 GOOS=linux GOARCH=$a go build -trimpath -ldflags "-s -w" -o "$d/$s" "./services/$s")
    printf 'FROM scratch\nCOPY %s /%s\nENV APP_VERSION=%s\nUSER 65532:65532\nENTRYPOINT ["/%s"]\n' "$s" "$s" "$t" "$s" > "$d/Dockerfile"
    docker build -q -t "remedy-zoo/storefront-$s:$t" "$d" >/dev/null
  done
  d=$W/img/api-bad; rm -rf "$d"; mkdir -p "$d/etc/faults"; cp "$W/img/api/api" "$d/"
  echo 0.5 > "$d/etc/faults/products-errors"      # internal/fault: half of GET /products answer 503
  printf 'FROM scratch\nCOPY api /api\nCOPY etc /etc\nENV APP_VERSION=%s-bad\nUSER 65532:65532\nENTRYPOINT ["/api"]\n' "$t" > "$d/Dockerfile"
  docker build -q -t "remedy-zoo/storefront-api:$t-bad" "$d" >/dev/null
  d=$W/img/loadgen; rm -rf "$d"; mkdir -p "$d"
  (cd "$REPO" && CGO_ENABLED=0 GOOS=linux GOARCH=$a go build -trimpath -ldflags "-s -w" -o "$d/loadgen" ./e2e/zoo/loadgen)
  printf 'FROM scratch\nCOPY loadgen /loadgen\nUSER 65532:65532\nENTRYPOINT ["/loadgen"]\n' > "$d/Dockerfile"
  docker build -q -t "remedy-zoo/loadgen:$t" "$d" >/dev/null
}

import_images() {
  local t; t=$(tag)
  # only the images built here: the node pulls postgres / alpine itself. (Importing a pulled multi-platform image
  # breaks the whole import under Docker's containerd image store — "content digest … not found" — and k3d still
  # reports success, so the result is checked.)
  local imgs=(remedy-zoo/storefront-web:$t remedy-zoo/storefront-api:$t remedy-zoo/storefront-api:$t-bad remedy-zoo/storefront-worker:$t remedy-zoo/loadgen:$t)
  # One import at a time per machine, and up to three tries: four clusters of one machine rebuilt at once lost two
  # imports ("ctr: failed to ingest … short read"), the same cluster alone imported fine (2026-12-13).
  local a have i miss
  for a in 1 2 3; do
    machine_lock "$ZOO_CACHE_DIR/import.lock" k3d image import -c "$CLUSTER" "${imgs[@]}" >&2 || true
    have=$(docker exec "k3d-$CLUSTER-server-0" crictl images -o json 2>/dev/null) || { log "cannot list the node's images"; exit 1; }
    miss=""
    for i in "${imgs[@]}"; do grep -qF "\"docker.io/$i\"" <<<"$have" || miss="$miss $i"; done
    [ -z "$miss" ] && return 0
    log "image import (try $a of 3): did not reach the cluster:$miss"
    sleep 5
  done
  log "image import failed"; exit 1
}

# machine_lock FILE CMD...: CMD runs while no other zoo of this machine holds FILE (waits up to 15 min, then runs anyway)
machine_lock() {
  local f=$1; shift
  mkdir -p "$(dirname "$f")"
  if [ -x /usr/bin/lockf ]; then /usr/bin/lockf -k -t 900 "$f" "$@" && return 0; local rc=$?; [ $rc = 75 ] || return $rc
  elif command -v flock >/dev/null 2>&1; then flock -w 900 -E 75 "$f" "$@" && return 0; local rc=$?; [ $rc = 75 ] || return $rc
  fi
  "$@"
}

# the gitops repo remedy opens PRs against: e2e/zoo/gitops with the image tag, tag `baseline` (reset target)
gitops_repo() {
  local g=$W/gitops t; t=$(tag)
  if [ -d "$g/.git" ]; then log "gitops repo exists: $g ($(git -C "$g" log -1 --format=%h))"; return; fi
  mkdir -p "$g" && cp -R "$ZOO/gitops/." "$g/"
  sed -i '' -e "s|@TAG@|$t|g" "$g/storefront/overlays/zoo/kustomization.yaml" 2>/dev/null || sed -i -e "s|@TAG@|$t|g" "$g/storefront/overlays/zoo/kustomization.yaml"
  cat > "$g/README.md" <<'MD'
# fault zoo gitops repo

storefront for the remedy-platform fault zoo (e2e/zoo). remedy opens PRs here (forge localgit); the zoo runner
merges them and applies `storefront/overlays/zoo` from main (as Argo CD would). Tag `baseline` = the state every
scenario starts from.
MD
  git -C "$g" init -q -b main
  git -C "$g" add -A
  git -C "$g" -c user.name="zoo harness" -c user.email="zoo@localhost" commit -qm "zoo baseline: storefront $t"
  git -C "$g" tag baseline
  log "gitops repo ready: $g"
}

# the zoo ledger: its own git repo, kept between runs as a bundle in the data repo (zoo/ledger.bundle)
ledger_restore() {
  local l=$W/ledger
  [ -d "$l/.git" ] && return
  if [ -f "$DATA/zoo/ledger.bundle" ]; then
    git clone -q "$DATA/zoo/ledger.bundle" "$l" && git -C "$l" remote remove origin
    log "zoo ledger restored from $DATA/zoo/ledger.bundle"
  else
    mkdir -p "$l" && git -C "$l" init -q -b main
    printf '# remedy fault zoo ledger\n\nzoo/synthetic outcomes, labeled from scenario ground truth. Not the real ledger.\n' > "$l/README.md"
    git -C "$l" add -A && git -C "$l" -c user.name="zoo harness" -c user.email="zoo@localhost" commit -qm "zoo ledger"
  fi
}

cmd_up() {
  rm -f "$W/cluster-integrity.json"  # a new cluster: its first clean reset takes the new cluster-level baseline (runner integrity.go)
  need docker k3d kubectl helm go git python3 curl nc
  docker info >/dev/null 2>&1 || { log "docker is not running (or this user may not use it)"; exit 1; }
  mkdir -p "$W"; chmod 700 "$W"
  [ -f "$W/images.before" ] || docker images --format '{{.Repository}}:{{.Tag}}' | sort -u > "$W/images.before"
  # everything that does not depend on something else runs at the same time: the image build next to the cluster
  # creation, then the image import, kube-prometheus-stack and Chaos Mesh side by side, then the rollout waits
  build_images_local & local bp=$!
  if ! exists; then
    ensure_cache
    log "creating k3d cluster $CLUSTER (memory $MEMORY)"
    k3d cluster create "$CLUSTER" --image "$K3S_IMAGE" --servers 1 --agents 0 --servers-memory "$MEMORY" --no-lb \
      --api-port "127.0.0.1:$API_PORT" --k3s-arg "--disable=traefik@server:0" --k3s-arg "--disable=servicelb@server:0" \
      --kubeconfig-update-default=false --kubeconfig-switch-context=false $(cache_args) ${ZOO_K3D_EXTRA:-} --wait --timeout 180s >&2
  fi
  (umask 077; k3d kubeconfig get "$CLUSTER" > "$W/kubeconfig")
  [ "$(kubectl config current-context)" = "k3d-$CLUSTER" ] || { log "kubeconfig is not the zoo's"; exit 1; }
  wait $bp || { log "image build failed"; exit 1; }
  import_images & local pi=$!
  ( kubectl create ns monitoring --dry-run=client -o yaml | kubectl apply -f - >/dev/null
    helm upgrade --install kps "$KPS_CHART" ${KPS_REPO:+--repo "$KPS_REPO"} --version "$KPS_VERSION" -n monitoring -f "$ZOO/cluster/kps-values.yaml" --wait --timeout 10m >&2 ) & local pk=$!
  ( helm upgrade --install chaos-mesh "$CHAOS_CHART" ${CHAOS_REPO:+--repo "$CHAOS_REPO"} --version "$CHAOS_VERSION" -n chaos-mesh --create-namespace \
      -f "$ZOO/cluster/chaos-values.yaml" --wait --timeout 10m >&2 ) & local pc=$!
  gitops_repo
  kubectl create ns "$NS" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
  wait $pi || { log "image import failed"; exit 1; }
  if [ "$(git -C "$W/gitops" rev-parse --abbrev-ref HEAD)" = main ] && [ -z "$(git -C "$W/gitops" status --porcelain)" ]; then
    kubectl apply -k "$W/gitops/storefront/overlays/zoo" >/dev/null
  fi
  kubectl create ns zoo-load --dry-run=client -o yaml | kubectl apply -f - >/dev/null
  kubectl apply -f - >/dev/null <<YAML
apiVersion: apps/v1
kind: Deployment
metadata: {name: users, namespace: zoo-load, labels: {app: users}}
spec:
  replicas: 1
  selector: {matchLabels: {app: users}}
  template:
    metadata: {labels: {app: users}}
    spec:
      containers:
        - name: loadgen
          image: remedy-zoo/loadgen:$(tag)
          args: [-t, "GET http://web.$NS:8080/ 4", -t, 'POST http://web.$NS:8080/orders 0.5 {"amount": 1200}', -t, 'POST http://web.$NS:8080/orders 0.03 {"amount": 0}']
          resources: {requests: {cpu: 20m, memory: 16Mi}, limits: {cpu: 200m, memory: 64Mi}}
YAML
  wait $pk || { log "kube-prometheus-stack failed"; exit 1; }
  kubectl apply -f "$ZOO/cluster/podmonitor.yaml" -f "$ZOO/cluster/slo-rules.yaml" -f "$REPO/deploy/alerts/kube-scaled-to-zero.yaml" -f "$REPO/deploy/alerts/kube-job-failures-repeated.yaml" -f "$REPO/deploy/alerts/service-red.yaml" -f "$REPO/deploy/alerts/consumer-lag.yaml" -f "$ZOO/cluster/service-red-family.yaml" >/dev/null
  kubectl apply -f "$ZOO/cluster/blackbox.yaml" >/dev/null
  local rp=()
  for d in postgres postgres-exporter api web worker; do kubectl -n "$NS" rollout status "deploy/$d" --timeout=180s >&2 & rp+=($!); done
  kubectl -n zoo-load rollout status deploy/users --timeout=120s >&2 & rp+=($!)
  local x; for x in "${rp[@]}"; do wait $x || { log "a deployment did not become ready"; exit 1; }; done
  wait $pc || { log "chaos mesh failed"; exit 1; }
  log "up. next: $0 status; $0 run [scenario…]   (REMEDY_ZOO_DIR=$W)"
}

cmd_status() {
  kubectl -n "$NS" get deploy,pods -o wide
  kubectl -n zoo-load get pods
  pf_prom
  curl -sG "http://127.0.0.1:$PROM_PORT/api/v1/query" --data-urlencode "query=ALERTS{alertstate=\"firing\",namespace=\"$NS\"}" |
    python3 -c 'import json,sys; r=json.load(sys.stdin)["data"]["result"]; print("firing:", ", ".join(sorted({x["metric"]["alertname"]+"/"+x["metric"].get("slo",x["metric"].get("pod","")) for x in r})) or "-")'
  kubectl top pods -A 2>/dev/null | sort -k4 -h | tail -8 || true
}

# pf_prom: a port-forward to the zoo's Prometheus for this shell (killed on exit)
pf_prom() {
  nc -z 127.0.0.1 "$PROM_PORT" 2>/dev/null && return
  # fds 3-9 closed: the forward must not inherit the zoo lock (a forward that outlives this shell would hold it for good)
  kubectl -n monitoring port-forward svc/kps-prometheus "$PROM_PORT:9090" >/dev/null 2>&1 3>&- 4>&- 5>&- 6>&- 7>&- 8>&- 9>&- &
  PF=$!; trap 'kill $PF 2>/dev/null || true' EXIT
  for _ in $(seq 40); do nc -z 127.0.0.1 "$PROM_PORT" 2>/dev/null && return; sleep 0.5; done
}

build_bin() {
  mkdir -p "$W/bin"
  (cd "$REPO" && go build -o "$W/bin/" ./cmd/remedy ./cmd/remedy-fixer-gitops && go build -o "$W/bin/zoo-runner" ./e2e/zoo/runner)
}

cmd_stop() {
  exists || { log "no cluster"; return; }
  k3d cluster stop "$CLUSTER" >&2
  log "stopped (images, config and Prometheus data kept; $0 start or $0 run brings it back)"
}

cmd_start() {
  exists || { log "no cluster: $0 up first"; exit 1; }
  running || k3d cluster start "$CLUSTER" --wait --timeout 180s >&2
  (umask 077; k3d kubeconfig get "$CLUSTER" > "$W/kubeconfig")
  for _ in $(seq 60); do kubectl get nodes 2>/dev/null | grep -q ' Ready' && break; sleep 3; done
  for d in kps-operator kps-kube-state-metrics; do kubectl -n monitoring rollout status "deploy/$d" --timeout=180s >&2 || true; done
  kubectl -n monitoring rollout status statefulset/prometheus-kps-prometheus --timeout=180s >&2 || true
  kubectl -n chaos-mesh rollout status deploy/chaos-controller-manager --timeout=180s >&2 || true
  # alert rules that came after `up` (kept in the repo): applied on every start, idempotent
  kubectl apply -f "$REPO/deploy/alerts/kube-scaled-to-zero.yaml" -f "$REPO/deploy/alerts/kube-job-failures-repeated.yaml" -f "$REPO/deploy/alerts/service-red.yaml" -f "$REPO/deploy/alerts/consumer-lag.yaml" -f "$ZOO/cluster/service-red-family.yaml" >/dev/null || log "could not apply deploy/alerts"
  # SLO rules (+ the Probe of SLO web-probe) and the users' side prober: also re-applied on every start, so a cluster
  # made before a change to them picks it up (lane zoob: its sed copy, as in cmd_lanes)
  kubectl create ns zoo-load --dry-run=client -o yaml | kubectl apply -f - >/dev/null
  kubectl apply -f "$ZOO/cluster/blackbox.yaml" -f "$ZOO/cluster/slo-rules.yaml" >/dev/null || log "could not apply the SLO rules"
  if kubectl get ns storefront-zoob >/dev/null 2>&1; then
    sed -e "s/storefront-zoo/storefront-zoob/g" -e "s/name: storefront-slos/name: storefront-slos-zoob/" "$ZOO/cluster/slo-rules.yaml" | kubectl apply -f - >/dev/null || log "could not apply the SLO rules of lane zoob"
  fi
  build_bin
  "$W/bin/zoo-runner" -reset -zoo "$ZOO" -work "$W" -repo "$REPO" -out "$W/start" -tag "$(tag)" -prom-port "$PROM_PORT" >&2
  log "started and reset to baseline"
}

cmd_check() {
  exists && running || { log "cluster not running"; exit 1; }
  (umask 077; k3d kubeconfig get "$CLUSTER" > "$W/kubeconfig")
  # no lock and no build into $W/bin (a run may be using those binaries): go run from this checkout
  (cd "$REPO" && go run ./e2e/zoo/runner -check -zoo "$ZOO" -work "$W" -repo "$REPO" -tag "$(tag)" -prom-port "$((PROM_PORT + 7))") >&2
}

cmd_run() {
  exists || { log "no cluster: $0 up first"; exit 1; }
  running || cmd_start
  (umask 077; k3d kubeconfig get "$CLUSTER" > "$W/kubeconfig")
  build_bin
  ledger_restore
  local out=${ZOO_OUT:-$DATA/zoo/$(date +%Y-%m-%d)}
  mkdir -p "$out"
  log "results → $out"
  model_ready || log "WARNING: the model endpoint is not ready: AI diagnoses will fail, rules still run"
  local rc=0
  awake "$W/bin/zoo-runner" -zoo "$ZOO" -work "$W" -repo "$REPO" -out "$out" -tag "$(tag)" -prom-port "$PROM_PORT" -model "$ZOO_MODEL" \
    -lanes "${ZOO_LANES:-1}" -set "${ZOO_SET:-main}" -regression "$REG" ${ZOO_DEADLINE:+-deadline "$ZOO_DEADLINE"} ${ZOO_CONFIG:+-config "$ZOO_CONFIG"} "$@" || rc=$?
  # keep the zoo ledger: a bundle in the data repo + the outcomes as plain files next to the results
  mkdir -p "$DATA/zoo"
  git -C "$W/ledger" bundle create "$DATA/zoo/ledger.bundle" --all >/dev/null 2>&1 || true
  rm -rf "$out/ledger-outcomes" && mkdir -p "$out/ledger-outcomes"
  [ -d "$W/ledger/outcomes" ] && cp -R "$W/ledger/outcomes/." "$out/ledger-outcomes/" || true
  return $rc
}

# lanes: a second copy of storefront for parallel scenarios (runner -lanes 2). Everything lane zoob needs: its own
# base + overlay in the gitops repo (a git step of one lane never touches the other; tag baseline moves to include
# it), the namespace, SLO rules and the PodMonitor for it, the kube-prometheus rules' namespace pattern, its own
# constant load.
cmd_lanes() {
  exists || { log "no cluster: $0 up first"; exit 1; }
  running || cmd_start
  local g=$W/gitops L added=0 lanes_wanted=("$@")
  [ ${#lanes_wanted[@]} -gt 0 ] || lanes_wanted=(zoob)   # zoo.sh lanes [LANE...]: zoob (default), zooc, ... each lane = one more namespace
  for L in "${lanes_wanted[@]}"; do
    case "$L" in zoo[a-z]|zoo[a-z][a-z]) ;; *) log "lane name $L: zoob, zooc, ... (zoo + letters)"; exit 1 ;; esac
    if [ ! -d "$g/storefront/base-$L" ]; then
      [ "$added" = 1 ] || [ -z "$(git -C "$g" status --porcelain)" ] || { log "gitops repo not clean"; exit 1; }
      cp -R "$g/storefront/base" "$g/storefront/base-$L"
      mkdir -p "$g/storefront/overlays/$L"
      sed -e "s|namespace: storefront-zoo|namespace: storefront-$L|" -e "s|resources: \[../../base\]|resources: [../../base-$L]|" \
        "$g/storefront/overlays/zoo/kustomization.yaml" > "$g/storefront/overlays/$L/kustomization.yaml"
      python3 - "$g/storefront/app.yaml" "$L" <<'PY'
import sys
p, l = sys.argv[1], sys.argv[2]
s = open(p).read()
if "{ name: %s }" % l not in s:
    s = s.replace("  - { name: zoo }\n", "  - { name: zoo }\n  - { name: %s }   # a further lane (zoo.sh lanes)\n" % l, 1)
open(p, "w").write(s)
PY
      added=1
    fi
  done
  if [ "$added" = 1 ]; then
    git -C "$g" add -A && git -C "$g" -c user.name="zoo harness" -c user.email="zoo@localhost" commit -qm "zoo: lanes ${lanes_wanted[*]}"
    git -C "$g" tag -f baseline >/dev/null
    log "gitops: lanes ${lanes_wanted[*]} added, baseline moved to $(git -C "$g" log -1 --format=%h)"
  fi
  [ -n "${ZOO_SKIP_LANES_HELM:-}" ] || helm upgrade --install kps "$KPS_CHART" ${KPS_REPO:+--repo "$KPS_REPO"} --version "$KPS_VERSION" -n monitoring -f "$ZOO/cluster/kps-values.yaml" --wait --timeout 10m >&2
  kubectl apply -f "$ZOO/cluster/podmonitor.yaml" >/dev/null
  for L in "${lanes_wanted[@]}"; do
    sed -e "s/storefront-zoo/storefront-$L/g" -e "s/name: storefront-slos/name: storefront-slos-$L/" "$ZOO/cluster/slo-rules.yaml" | kubectl apply -f - >/dev/null
    kubectl create ns "storefront-$L" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
    kubectl apply -k "$g/storefront/overlays/$L" >/dev/null
    for d in postgres postgres-exporter api web worker; do kubectl -n "storefront-$L" rollout status "deploy/$d" --timeout=180s >&2; done
    kubectl apply -f - >/dev/null <<YAML
apiVersion: apps/v1
kind: Deployment
metadata: {name: users-$L, namespace: zoo-load, labels: {app: users-$L}}
spec:
  replicas: 1
  selector: {matchLabels: {app: users-$L}}
  template:
    metadata: {labels: {app: users-$L}}
    spec:
      containers:
        - name: loadgen
          image: remedy-zoo/loadgen:$(tag)
          args: [-t, "GET http://web.storefront-$L:8080/ 4", -t, 'POST http://web.storefront-$L:8080/orders 0.5 {"amount": 1200}', -t, 'POST http://web.storefront-$L:8080/orders 0.03 {"amount": 0}']
          resources: {requests: {cpu: 20m, memory: 16Mi}, limits: {cpu: 200m, memory: 64Mi}}
YAML
    kubectl -n zoo-load rollout status "deploy/users-$L" --timeout=120s >&2
    log "lane $L ready (storefront-$L). ZOO_LANES=2 $0 run runs two scenarios at once; ZOO_SPARE_LANES=1 keeps one more lane reset in the background"
  done
}

# exporter: postgres-exporter for the db_state context, in a zoo whose gitops repo predates it (fresh `up` copies it from
# e2e/zoo/gitops). Adds the manifest + the query file to every base (base, base-zoob), commits, moves tag baseline,
# extends the PodMonitor and applies the overlays. Idempotent.
cmd_exporter() {
  exists || { log "no cluster: $0 up first"; exit 1; }
  running || cmd_start
  local g=$W/gitops b o changed=0
  [ -z "$(git -C "$g" status --porcelain)" ] || { log "gitops repo not clean"; exit 1; }
  for b in "$g"/storefront/base "$g"/storefront/base-*; do
    [ -d "$b" ] || continue
    [ -f "$b/postgres-exporter.yaml" ] && continue
    cp "$ZOO/gitops/storefront/base/postgres-exporter.yaml" "$ZOO/gitops/storefront/base/postgres-exporter-queries.yaml" "$b/"
    python3 - "$b/kustomization.yaml" "$ZOO/gitops/storefront/base/kustomization.yaml" <<'PY'
import sys, re
p, src = sys.argv[1:]
s, want = open(p).read(), open(src).read()
new = want[want.index("resources:"):]
s = re.sub(r"resources: \[[^\]]*\]\n?", lambda m: new, s, count=1)
if "postgres-exporter" not in s:
    sys.exit("kustomization.yaml: no resources line to extend")
open(p, "w").write(s)
PY
    changed=1
  done
  if [ "$changed" = 1 ]; then
    git -C "$g" add -A && git -C "$g" -c user.name="zoo harness" -c user.email="zoo@localhost" commit -qm "zoo: postgres-exporter (db_state evidence)"
    git -C "$g" tag -f baseline >/dev/null
    log "gitops: postgres-exporter added, baseline moved to $(git -C "$g" log -1 --format=%h)"
  fi
  kubectl apply -f "$ZOO/cluster/podmonitor.yaml" >/dev/null
  for o in "$g"/storefront/overlays/*/; do
    kubectl apply -k "$o" >/dev/null
    kubectl -n "storefront-$(basename "$o")" rollout status deploy/postgres-exporter --timeout=180s >&2
  done
  log "exporter ready"
}

# replay: fixtures (default: the newest fixture set in the data repo) → results under $DATA/zoo/replay/results/<label>
cmd_replay() {
  local fx=${ZOO_FIXTURES:-}
  if [ "${1:-}" = --regression ]; then shift; fx=$REG; fi
  if [ -z "$fx" ]; then fx=$(ls -d "$DATA"/zoo/replay/fixtures/*/ 2>/dev/null | sort | tail -1); fx=${fx%/}; fi
  [ -n "$fx" ] || { log "no fixtures (ZOO_FIXTURES)"; exit 1; }
  (cd "$REPO" && go run ./e2e/zoo/runner -model "$ZOO_MODEL" -replay -zoo "$ZOO" -repo "$REPO" -work "$W" -fixtures "$fx" \
    -out "${ZOO_REPLAY_OUT:-$DATA/zoo/replay/results}" ${ZOO_CONFIG:+-config "$ZOO_CONFIG"} "$@")
}

# regress: regression fixtures from a run's per-run fixtures (labeled from the scenario catalog, TSDB sliced)
cmd_regress() {
  local src=${1:?per-run fixture directory}; shift
  (cd "$REPO" && go run ./e2e/zoo/runner -zoo "$ZOO" -repo "$REPO" -work "$W" -regression "$REG" -capture-regression "$src" "$@")
}

# score: per-scenario table, summary, repeats and arm comparison of result directories (README「评分」)
cmd_score() {
  (cd "$REPO" && go run ./e2e/zoo/score "$@")
}

cmd_down() {
  if exists; then k3d cluster delete "$CLUSTER" >&2; fi
  rm -f "$W/kubeconfig"
  # docker images the zoo added: its own builds, and k3d's / k3s' images if they were not there before
  local before=$W/images.before
  docker images --format '{{.Repository}}:{{.Tag}}' | grep '^remedy-zoo/' | xargs -r docker rmi >/dev/null 2>&1 || true
  if [ -f "$before" ]; then
    for i in $(docker images --format '{{.Repository}}:{{.Tag}}' | grep -E '^(rancher/k3s|ghcr.io/k3d-io/)' || true); do
      grep -qxF "$i" "$before" || docker rmi "$i" >/dev/null 2>&1 || true
    done
    rm -f "$before"
  fi
  docker images --format '{{.Repository}}:{{.Tag}}' | grep -E '^(remedy-zoo/|rancher/k3s|ghcr.io/k3d-io/)' >&2 || log "zoo images removed"
  log "down (kept $W)"
}

# ---- image pull cache and rebuild

# The pull-through caches (docker.io, quay.io, ghcr.io, registry.k8s.io) are four `registry:2` containers on the docker
# network zoo-net; the k3s nodes of a new cluster use them as mirrors, so the ~600 MB of images are pulled from the
# internet once per machine (a rebuilt cluster takes about 45 s instead of 120 s). `zoo.sh cache` sets them up once;
# `up` uses them when they are there (ZOO_NO_CACHE=1: not).
ZOO_CACHE_DIR=${ZOO_CACHE_DIR:-$HOME/.cache/remedy-zoo}
cache_args() {
  [ -z "${ZOO_NO_CACHE:-}" ] && [ -f "$ZOO_CACHE_DIR/registries.yaml" ] && docker network inspect zoo-net >/dev/null 2>&1 \
    && docker ps --format '{{.Names}}' | grep -q '^zoo-cache-' \
    && printf '%s' "--network zoo-net --registry-config $ZOO_CACHE_DIR/registries.yaml"
  return 0
}
# ensure_cache: say when a new cluster will pull from the internet, and repair the one way that happened unnoticed: the
# cache containers ran on three machines but registries.yaml was missing, so every rebuild there pulled ~600 MB from the
# internet (one cluster: 411 s and a timed-out postgres pull; with the file: 67 s) (2026-12-13).
ensure_cache() {
  [ -n "${ZOO_NO_CACHE:-}" ] && return 0
  local n; n=$(docker ps --format '{{.Names}}' | grep -c '^zoo-cache-' || true)
  if [ "$n" -eq 0 ]; then
    log "no image pull cache running on this machine: the new cluster pulls its images from the internet (\`$0 cache\` once per machine)"
  elif [ ! -f "$ZOO_CACHE_DIR/registries.yaml" ]; then
    write_registries
    log "image pull cache: $n containers run but $ZOO_CACHE_DIR/registries.yaml was missing (the cluster would not use them): written"
  fi
}
write_registries() {
  mkdir -p "$ZOO_CACHE_DIR"
  cat > "$ZOO_CACHE_DIR/registries.yaml" <<'YAML'
mirrors:
  docker.io:
    endpoint: ["http://zoo-cache-docker:5000"]
  quay.io:
    endpoint: ["http://zoo-cache-quay:5000"]
  ghcr.io:
    endpoint: ["http://zoo-cache-ghcr:5000"]
  registry.k8s.io:
    endpoint: ["http://zoo-cache-k8s:5000"]
YAML
}
cmd_cache() {
  docker network inspect zoo-net >/dev/null 2>&1 || docker network create zoo-net >/dev/null
  local n up
  for n in "docker https://registry-1.docker.io" "quay https://quay.io" "ghcr https://ghcr.io" "k8s https://registry.k8s.io"; do
    set -- $n; up=$2
    if docker inspect "zoo-cache-$1" >/dev/null 2>&1; then docker start "zoo-cache-$1" >/dev/null 2>&1 || true
    else docker run -d --restart unless-stopped --name "zoo-cache-$1" --network zoo-net -v "zoo-cache-$1:/var/lib/registry" \
           -e REGISTRY_PROXY_REMOTEURL="$up" registry:2 >/dev/null && log "cache zoo-cache-$1 <- $up"
    fi
  done
  write_registries
  log "image pull cache ready ($(docker ps --format '{{.Names}}' | grep -c '^zoo-cache-') containers, $ZOO_CACHE_DIR/registries.yaml); \`up\` uses it from now on"
}

# rebuild [LANE...]: delete the cluster and build it again, then add the lanes named (zoob, zooc, ...). The work dir (gitops,
# database baseline, ledgers, results) stays; the gitops repo goes back to its baseline tag. A cancelled or broken cluster
# is faster to rebuild (about a minute) than to reset.
# rebuild (no LANE): the lanes the cluster had (the gitops overlays besides zoo), and then the reset `start` does, all under
# one zoo lock: what the queue runs with `reset: rebuild`. Unlike a reset it also drops what nobody knows of (a load
# generator a killed batch left in zoo-load kept two clusters unhealthy through every reset, 2026-12-13).
cmd_rebuild() {
  local lanes=() then_reset= d
  if [ $# -gt 0 ]; then lanes=("$@")
  else
    then_reset=1
    for d in "$W/gitops/storefront/overlays"/zoo?*; do [ -d "$d" ] && lanes+=("$(basename "$d")"); done
  fi
  exists && { k3d cluster delete "$CLUSTER" >&2 || { log "could not delete $CLUSTER"; exit 1; }; }
  local g=$W/gitops
  if [ -d "$g/.git" ]; then
    git -C "$g" checkout -q -f main && git -C "$g" reset -q --hard baseline && git -C "$g" clean -qfd
    log "gitops back at its baseline"
  fi
  cmd_up
  if [ ${#lanes[@]} -gt 0 ]; then ZOO_SKIP_LANES_HELM=1 cmd_lanes "${lanes[@]}"; fi
  # the new database is at its baseline already: the reset does not rebuild it (runner ZOO_RESET_FRESH_DB)
  if [ -n "$then_reset" ]; then ZOO_RESET_FRESH_DB=1 cmd_start; fi
}

case "${1:-}" in
  up | run | start | stop | lanes | exporter | down | rebuild) zoo_lock "$@" ;;
esac
case "${1:-}" in
  up) cmd_up ;;
  run) shift; cmd_run "$@" ;;
  status) cmd_status ;;
  check) cmd_check ;;
  lanes) shift; cmd_lanes "$@" ;;
  exporter) cmd_exporter ;;
  replay) shift; cmd_replay "$@" ;;
  regress) shift; cmd_regress "$@" ;;
  score) shift; cmd_score "$@" ;;
  stop) cmd_stop ;;
  start) cmd_start ;;
  down) cmd_down ;;
  cache) cmd_cache ;;
  rebuild) shift; cmd_rebuild "$@" ;;
  *) sed -n '2,20p' "$0"; exit 2 ;;
esac
