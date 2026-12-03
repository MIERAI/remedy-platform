#!/usr/bin/env bash
# M4 demo (design §4.3): experience migration from AI diagnoses to a rule, reproducibly.
#
#   eval/demo-m4.sh [LEDGER_SNAPSHOT]
#
# 1. copies a ledger snapshot exported by `remedy eval` (default: the opus run 2 snapshot in
#    $REMEDY_DATA/eval-snapshots) into a temp dir and makes it a git repo — standing for the data repo after the
#    eval outcomes were reviewed and merged;
# 2. runs `remedy learn` against it (strong model drafts rules for categories with >= 3 confirmed AI
#    diagnoses and no existing rule; the platform validates each draft on every case);
# 3. shows the drafted rule, the validation table and the PR description, and the PR branches on the
#    ledger repo. Nothing is merged: main stays as it was.
#
# Needs: go, git, the claude CLI (paid call to claude-opus-5-5, ~$1–3), a ledger snapshot from your own
# `remedy eval` run and a synthetic incident dataset (DATASET; only INC-1* bundles are read). Neither is shipped
# with this repository.
set -euo pipefail
ROOT=$(cd "$(dirname "$0")/.." && pwd)
SNAP=${1:?usage: eval/demo-m4.sh <ledger snapshot dir from remedy eval>}
DATASET=${DATASET:?set DATASET to the incident bundle directory}
WORK=$(mktemp -d "${TMPDIR:-/tmp}/remedy-m4-demo.XXXXXX")
echo "== 工作目录: $WORK"

cp -R "$SNAP" "$WORK/ledger"
git -C "$WORK/ledger" init -q -b main
git -C "$WORK/ledger" add -A
git -C "$WORK/ledger" -c user.name=demo -c user.email=demo@localhost -c commit.gpgsign=false commit -q -m "eval outcomes + cases (reviewed)"
echo "== ledger 仓库: $(find "$WORK/ledger/outcomes" -name '*.json' | wc -l | tr -d ' ') 个 outcome, $(find "$WORK/ledger/cases" -name '*.json' | wc -l | tr -d ' ') 个 case"
echo "== AI 确认正确的 outcome 按类别:"
for f in $(find "$WORK/ledger/outcomes" -name '*.json' | sort); do
  python3 -c 'import json,sys; o=json.load(open(sys.argv[1])); print(o["category"] or "(无结论)", o["human"])' "$f"
done | sort | uniq -c

(cd "$ROOT" && go build -o "$WORK/remedy" ./cmd/remedy)
echo
echo "== remedy learn"
(cd "$ROOT" && "$WORK/remedy" learn --ledger "$WORK/ledger" --rules "$ROOT/rules" --dataset "$DATASET" --out "$WORK/out" --effort "${EFFORT:-low}")

echo
echo "== ledger 仓库上的分支 (PR) —— 没有合并:"
git -C "$WORK/ledger" branch --list
echo "main:"
git -C "$WORK/ledger" log --oneline main
for b in $(git -C "$WORK/ledger" branch --list 'remedy/*' --format='%(refname:short)'); do
  echo "-- $b 的改动:"
  git -C "$WORK/ledger" diff --stat main "$b"
done
echo "PR 元数据:"; find "$WORK/ledger/.git/remedy-prs" -name '*.json' 2>/dev/null || echo "(无)"
