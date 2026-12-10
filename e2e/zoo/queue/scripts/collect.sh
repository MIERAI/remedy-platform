# print what a batch produced (Env: ZQ_BATCH). Markers start with @@.
B=$(x "$ZQ_BATCH")
echo "@@STATUS"
echo "rc=$(cat "$B/rc" 2>/dev/null)"
pid=$(cat "$B/pid" 2>/dev/null); if [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null; then echo "alive=1"; else echo "alive=0"; fi
echo "chunks=$(wc -l < "$B/chunks.txt" 2>/dev/null | tr -d ' ')"
if [ -f "$B/feed" ]; then   # a feed batch (2026-12-09): lines appended, END written, the runner's idle file
  echo "feed=1"; echo "fed=$(grep -c . "$B/feed")"; grep -qx END "$B/feed" && echo "feed_end=1"
  cat "$B/idle" 2>/dev/null
fi
echo "@@META"; cat "$B/meta" 2>/dev/null
echo "@@CHUNKS"; cat "$B/chunks.txt" 2>/dev/null
echo "@@OUTAGE"; cat "$B/outage.txt" 2>/dev/null
if [ -f "$B/feed" ] && grep -q "^export ZQ_CHECK_OUTAGE='1'" "$B/env" 2>/dev/null; then
  for d in "$B"/c[0-9][0-9][0-9]/*/; do [ -d "$d" ] && echo "$(basename "$d") $(cat "$d"*.log 2>/dev/null | grep -c -E "$ZQ_OUTAGE_RE")"; done
fi
echo "@@HOLDS"; cat "$B/holds.txt" 2>/dev/null
echo "@@UNRUN"; cat "$B/unrun.txt" 2>/dev/null
echo "@@LOG"; tail -n 5 "$B/log" 2>/dev/null
for f in "$B"/c[0-9][0-9][0-9]/results.json; do [ -f "$f" ] && { echo "@@RESULTS"; cat "$f"; echo; }; done
echo "@@END"
