# x: expand a leading ~ (the paths in the queue config are written with ~)
x() { case "$1" in "~") echo "$HOME" ;; "~/"*) echo "$HOME/${1#\~/}" ;; *) echo "$1" ;; esac; }
# prune_pr_meta GITOPS_DIR OUT_FILE: remove the PR metadata (.git/remedy-prs/*/*.json) of branches that no longer exist
# in the gitops repo (the batch prologue deletes remedy/* branches; their metadata would make every later proposal on the
# same target report "pr-open"). Called only while the cluster is ours and idle (batch start). Lists what it removed.
prune_pr_meta() {
  local g=$1 out=$2 f b
  for f in "$g"/.git/remedy-prs/*/*.json; do
    [ -f "$f" ] || continue
    b=$(sed -n 's/^ *"branch": *"\([^"]*\)".*/\1/p' "$f" | head -1)
    [ -n "$b" ] || continue
    git -C "$g" show-ref --verify -q "refs/heads/$b" && continue
    rm -f "$f" && echo "$(basename "$f") branch=$b" >> "$out"
  done
}
