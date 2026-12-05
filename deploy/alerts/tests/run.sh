#!/bin/bash
# Unit tests of deploy/alerts with promtool (synthetic series → expected alerts). Needs promtool on PATH or docker.
# Each <name>.test.yaml tests deploy/alerts/<name>.yaml; the PrometheusRule's spec is extracted into a plain rule file.
set -euo pipefail
D=$(cd "$(dirname "$0")" && pwd)
W=$(mktemp -d); trap 'rm -rf "$W"' EXIT
for t in "$D"/*.test.yaml; do
  n=$(basename "$t" .test.yaml)
  awk '/^spec:/{f=1;next} f' "$D/../$n.yaml" | sed 's/^  //' > "$W/$n.rules.yaml"
  cp "$t" "$W/"
done
cd "$W"
if command -v promtool >/dev/null; then
  promtool test rules ./*.test.yaml
else
  docker run --rm -v "$W:/w" -w /w --entrypoint promtool prom/prometheus:v2.53.2 test rules $(ls ./*.test.yaml)
fi
