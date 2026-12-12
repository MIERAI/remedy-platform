package main

// Resetting a cluster is the queue's business, not a hand-typed command (2026-12-11: cancelling a job killed its batch
// and left the cluster dirty, the controller then found it "unhealthy" and never gave it work again until somebody
// reset it by hand). The reset is `zoo.sh start`: the cluster is started if it is stopped, the rules are applied, and
// the runner resets every lane to the baseline (and writes the clean stamps). It runs detached on the machine and
// holds the zoo lock, so the probe finds the cluster busy until it is done.

import (
	"context"
	"fmt"
	"strings"
)

// ResetScript starts the reset of cl on m, detached; its log is <work>/queue/reset-<time>.log.
func ResetScript(m *Machine, cl *Cluster) string {
	return fmt.Sprintf(`W="$(x %s)"; R="$(x %s)"; mkdir -p "$W/queue"; L="$W/queue/reset-$(date +%%Y%%m%%d-%%H%%M%%S).log"
# detached the way a batch is (exec.go LaunchScript): setsid where it exists. A plain nohup is killed with its session
# when the ssh / wsl.exe call ends: on the Windows machine (WSL) neither the auto reset nor a hand-typed reset ever ran
# (2026-12-12: no log file, no process, the cluster stayed unhealthy)
heal_cluster "$W" >> "$L" 2>&1
CMD='cd "$1" && REMEDY_ZOO_DIR="$2" ./e2e/zoo/zoo.sh start'
if command -v setsid >/dev/null 2>&1; then setsid -f bash -c "$CMD" _ "$R" "$W" > "$L" 2>&1 < /dev/null; else nohup bash -c "$CMD" _ "$R" "$W" > "$L" 2>&1 < /dev/null & fi
echo "reset started: $L"
`, shq(cl.WorkDir), shq(m.Repo))
}

// HealScript: stop what keeps a batch from starting on an idle cluster (a stray port-forward holding the zoo lock, a rule no
// apply can update). Cheap and safe: nothing runs there, a full reset is not needed. A reset runs it first too, because a
// stray lock holder would block the reset itself.
func HealScript(cl *Cluster) string {
	return fmt.Sprintf("W=\"$(x %s)\"\nheal_cluster \"$W\"\n", shq(cl.WorkDir))
}

// startReset runs ResetScript and logs what happened; false = it could not be started.
func (e *Engine) startReset(ctx context.Context, m *Machine, cl *Cluster, why string) bool {
	out, err := e.tr.Run(ctx, m, ResetScript(m, cl))
	if err != nil {
		e.logf("reset of %s/%s (%s) could not be started: %v", m.Label, cl.Name, why, err)
		return false
	}
	e.logf("reset of %s/%s started (%s): %s", m.Label, cl.Name, why, strings.TrimSpace(out))
	e.hot = true
	return true
}

// ResetTargets: the clusters named by "machine/cluster" or "all" (every cluster of the config).
func (c *Config) ResetTargets(arg string) ([]struct {
	M  *Machine
	Cl *Cluster
}, error) {
	var out []struct {
		M  *Machine
		Cl *Cluster
	}
	for i := range c.Machines {
		m := &c.Machines[i]
		for j := range m.Clusters {
			cl := &m.Clusters[j]
			if arg == "all" || arg == clusterKey(m.Label, cl.Name) {
				out = append(out, struct {
					M  *Machine
					Cl *Cluster
				}{m, cl})
			}
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no cluster %q in the config (machine/cluster, or all)", arg)
	}
	return out, nil
}
