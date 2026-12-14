# probe one cluster: prints key=value lines. Env: ZQ_WORK. Read only. Process patterns use the [x]yz trick so the
# probe never matches its own command line.
W=$(x "$ZQ_WORK")
HOLD=${ZOO_HOLD_FILE:-$HOME/.zoo-hold}
echo "hold=$([ -f "$HOLD" ] && echo 1 || echo 0)"
if [ "$(uname -s)" = Darwin ]; then
  tot=$(sysctl -n hw.memsize); pct=$(memory_pressure 2>/dev/null | awk '/free percentage/ {gsub("%","",$NF); print $NF}')
  echo "free_mb=$(( tot / 1048576 * ${pct:-0} / 100 ))"
  echo "load=$(sysctl -n vm.loadavg | awk '{print $2}')"
else
  echo "free_mb=$(awk '/MemAvailable/ {print int($2/1024)}' /proc/meminfo)"
  echo "load=$(cut -d' ' -f1 /proc/loadavg)"
fi
echo "runners=$(pgrep -f "[-]work $W( |\$)" | wc -l | tr -d ' ')"
echo "locks=$(pgrep -f "$W/[z]oo.lock" | wc -l | tr -d ' ')"
echo "other_runner=$(pgrep -f "[b]in/zoo-runner" | wc -l | tr -d ' ')"
# a cluster nothing runs on but where a batch could not start: a stray lock holder, a rule no apply can update
if [ "$(pgrep -f "[-]work $W( |\$)" | wc -l | tr -d ' ')" = 0 ] && [ "$(pgrep -f "$W/[z]oo.lock" | wc -l | tr -d ' ')" = 0 ]; then
  echo "stray=$(stray_holders "$W" | tr '\n' ',' | sed 's/,$//')"
  echo "bad_rules=$(bad_rules "$W" | tr '\n' ',' | sed 's/,$//')"
fi
if [ -n "${ZQ_BUSY:-}" ]; then
  if bash -c "$ZQ_BUSY" >/dev/null 2>&1; then echo "busy_cmd=1"; else echo "busy_cmd=0"; fi
fi
if [ -n "${ZQ_HEALTH:-}" ]; then
  if bash -c "$ZQ_HEALTH" >/dev/null 2>&1; then echo "unhealthy=0"; else
    echo "unhealthy=1"
    if [ -n "${ZQ_HEALTH_WHY:-}" ]; then
      w=$(bash -c "$ZQ_HEALTH_WHY" 2>&1 | tr '\n' ' ' | tr -s ' ' | cut -c1-300)
      [ -n "$w" ] && echo "why=$w"
    fi
  fi
fi
# details (queue.yaml probe_details, metrics only): does the cluster API answer on this machine (a dead port forward or
# docker publish makes the cluster unhealthy while the machine answers), cleanup leases still pending in the work dir,
# pods that finished (Succeeded / Failed / Unknown) and were not removed. Read only.
if [ "${ZQ_DETAILS:-}" = 1 ]; then
  n=0; for f in "$W"/pending-cleanup/*.json; do [ -f "$f" ] && n=$((n+1)); done; echo "leases=$n"
  if [ -f "$W/kubeconfig" ] && KUBECONFIG=$W/kubeconfig kubectl --request-timeout=5s get --raw /readyz >/dev/null 2>&1; then
    echo "api_ok=1"
    if pods=$(KUBECONFIG=$W/kubeconfig kubectl --request-timeout=10s get pods -A --no-headers --field-selector=status.phase!=Running,status.phase!=Pending 2>/dev/null); then
      echo "finished_pods=$(printf '%s' "$pods" | grep -c .)"
    fi
  else
    echo "api_ok=0"
  fi
fi
