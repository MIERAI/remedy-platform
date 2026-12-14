#!/usr/bin/env bash
# The replay gate of a refactoring step (architecture v2, design §6.27): replay a corpus written once before the
# refactoring (REMEDY_REPLAY_CORPUS=<dir> go test ./internal/server -run TestReplayCorpus) with the remedy binary of
# the current tree. Exit 1 on any difference in any variant.
#   scripts/replay-gate.sh <corpus-dir>
set -euo pipefail
ROOT=$(cd "$(dirname "$0")/.." && pwd)
CORPUS=${1:?usage: replay-gate.sh <corpus-dir>}
BIN=$(mktemp -d); trap 'rm -rf "$BIN"' EXIT
(cd "$ROOT" && go build -o "$BIN/remedy" ./cmd/remedy)
fail=0
for v in "$CORPUS"/*/; do
  v=${v%/}
  traces=$v/traces
  [[ -d $traces ]] || traces=$v/state/traces
  printf '%-20s ' "$(basename "$v")"
  if ! (cd "$v" && "$BIN/remedy" replay --trace "$traces" --config "$v/remedy.yaml" | tail -n 1); then
    "$BIN/remedy" replay --trace "$traces" --config "$v/remedy.yaml" | head -n 40 || true
    fail=1
  fi
done
exit $fail
