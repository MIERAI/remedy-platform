# x: expand a leading ~ (the paths in the queue config are written with ~)
x() { case "$1" in "~") echo "$HOME" ;; "~/"*) echo "$HOME/${1#\~/}" ;; *) echo "$1" ;; esac; }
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
