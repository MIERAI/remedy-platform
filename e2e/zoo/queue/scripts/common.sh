# x: expand a leading ~ (the paths in the queue config are written with ~)
x() { case "$1" in "~") echo "$HOME" ;; "~/"*) echo "$HOME/${1#\~/}" ;; *) echo "$1" ;; esac; }
# stray_holders WORKDIR: pids of kubectl port-forwards that hold the cluster's zoo.lock open. A port-forward started under the
# lock inherits it; when its runner or zoo.sh is killed before it can stop the forward, the forward lives on and keeps the lock
# (2026-12-12: a forward from 17:14 blocked every batch on a cluster until 21:18). Only meaningful while nothing runs there.
stray_holders() {
  local pids p
  if command -v lsof >/dev/null 2>&1; then pids=$(lsof -t "$1/zoo.lock" 2>/dev/null)
  elif command -v fuser >/dev/null 2>&1; then pids=$(fuser "$1/zoo.lock" 2>/dev/null | tr -cs '0-9' ' ')
  fi
  for p in $pids; do
    case "$(ps -o args= -p "$p" 2>/dev/null)" in kubectl*port-forward*) echo "$p" ;; esac
  done
}
# bad_rules WORKDIR: "namespace/name" of PrometheusRules whose last-applied annotation holds a resourceVersion (they were
# created from a dump of another object): every later kubectl apply of the rule fails with "resourceVersion: Invalid value: 0".
bad_rules() {
  KUBECONFIG=$1/kubeconfig kubectl get prometheusrule -A -o jsonpath='{range .items[*]}{.metadata.namespace}/{.metadata.name}{"\t"}{.metadata.annotations.kubectl\.kubernetes\.io/last-applied-configuration}{"\n"}{end}' 2>/dev/null |
    awk -F'\t' 'index($2, "\"resourceVersion\"") { print $1 }'
}
# heal_cluster WORKDIR: stop strays, delete the bad rules (the next rule sync of a batch creates them again) and the integrity
# baseline that holds their old annotations (a re-created rule would show as changed). Prints what it did.
heal_cluster() {
  local p n bad
  for p in $(stray_holders "$1"); do kill "$p" 2>/dev/null && echo "stopped stray lock holder (kubectl port-forward) pid $p"; done
  bad=$(bad_rules "$1")
  for n in $bad; do
    KUBECONFIG=$1/kubeconfig kubectl -n "${n%%/*}" delete prometheusrule "${n#*/}" >/dev/null 2>&1 && echo "deleted prometheusrule $n (stale resourceVersion in last-applied)"
  done
  [ -n "$bad" ] && rm -f "$1/cluster-integrity.json"
  return 0
}
# lines of a scenario's logs that mean the model call was cut off (429 / 5xx / connection / timeout / retry): batch.sh
# counts them per chunk, collect.sh per scenario of a feed batch (2026-12-09)
ZQ_OUTAGE_RE='HTTP Error (429|5[0-9][0-9])|URLError|ConnectionError|timeout after|retry [0-9]+/[0-9]+ after'
# prune_pr_meta GITOPS_DIR OUT_FILE: remove the PR metadata (.git/remedy-prs/*/*.json) of branches that no longer exist
# in the gitops repo (the batch prologue deletes remedy/* branches; their metadata would make every later proposal on the
# same target report "pr-open"). Called only while the cluster is ours and idle (batch start). OUT_FILE is always written:
# the counts before and after, then one line per removed entry.
prune_pr_meta() {
  local g=$1 out=$2 f b before=0 after=0 removed=""
  for f in "$g"/.git/remedy-prs/*/*.json; do
    [ -f "$f" ] || continue
    before=$((before+1))
    b=$(sed -n 's/^ *"branch": *"\([^"]*\)".*/\1/p' "$f" | head -1)
    if [ -n "$b" ] && ! git -C "$g" show-ref --verify -q "refs/heads/$b"; then
      rm -f "$f" && removed="$removed$(basename "$f") branch=$b"$'\n'
    fi
  done
  for f in "$g"/.git/remedy-prs/*/*.json; do [ -f "$f" ] && after=$((after+1)); done
  { echo "before=$before after=$after removed=$((before-after))"; printf '%s' "$removed"; } > "$out"
}
