package main

// Resetting a cluster is the queue's business, not a hand-typed command (2026-12-11: cancelling a job killed its batch
// and left the cluster dirty, the controller then found it "unhealthy" and never gave it work again until somebody
// reset it by hand). The reset is `zoo.sh start`: the cluster is started if it is stopped, the rules are applied, and
// the runner resets every lane to the baseline (and writes the clean stamps). With `reset: rebuild` it is
// `zoo.sh rebuild`: the cluster is deleted and built again with the lanes it had, then reset the same way, under one
// zoo lock. It runs detached on the machine and holds the zoo lock, so the probe finds the cluster busy until it is done.

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Reset modes (config reset:).
const (
	ResetStart   = "start"   // zoo.sh start: every lane back to the baseline in the cluster as it is
	ResetRebuild = "rebuild" // zoo.sh rebuild: a new cluster with the same lanes, then the same reset
)

// ResetScript starts the reset of cl on m, detached; its log is <work>/queue/reset-<time>.log. mode: ResetStart or
// ResetRebuild ("" = ResetStart).
func ResetScript(m *Machine, cl *Cluster, mode string) string {
	if mode != ResetRebuild {
		mode = ResetStart
	}
	return fmt.Sprintf(`W="$(x %s)"; R="$(x %s)"; mkdir -p "$W/queue"; L="$W/queue/reset-$(date +%%Y%%m%%d-%%H%%M%%S).log"
# detached the way a batch is (exec.go LaunchScript): setsid where it exists. A plain nohup is killed with its session
# when the ssh / wsl.exe call ends: on the Windows machine (WSL) neither the auto reset nor a hand-typed reset ever ran
# (2026-12-12: no log file, no process, the cluster stayed unhealthy)
heal_cluster "$W" >> "$L" 2>&1
CMD='cd "$1" && REMEDY_ZOO_DIR="$2" ./e2e/zoo/zoo.sh %s'
if command -v setsid >/dev/null 2>&1; then setsid -f bash -c "$CMD" _ "$R" "$W" > "$L" 2>&1 < /dev/null; else nohup bash -c "$CMD" _ "$R" "$W" > "$L" 2>&1 < /dev/null & fi
echo "reset started: $L"
`, shq(cl.WorkDir), shq(m.Repo), mode)
}

// HealScript: stop what keeps a batch from starting on an idle cluster (a stray port-forward holding the zoo lock, a rule no
// apply can update). Cheap and safe: nothing runs there, a full reset is not needed. A reset runs it first too, because a
// stray lock holder would block the reset itself.
func HealScript(cl *Cluster) string {
	return fmt.Sprintf("W=\"$(x %s)\"\nheal_cluster \"$W\"\n", shq(cl.WorkDir))
}

// Reset triggers (zoo_queue_resets_total{trigger}).
const (
	TriggerAuto   = "auto"   // auto_reset: an idle cluster stayed unhealthy
	TriggerCancel = "cancel" // the batch of a cancelled job was killed on it
	TriggerManual = "manual" // zoo-queue reset (a separate process: it leaves a note in <state>/resets for the controller)
)

// resetSettle: probes this soon after a reset was started do not end it (zoo.sh may not hold the zoo lock yet).
const resetSettle = 30 * time.Second

// startReset runs ResetScript and logs what happened; false = it could not be started (counted as a failed reset).
func (e *Engine) startReset(ctx context.Context, m *Machine, cl *Cluster, trigger, why string) bool {
	out, err := e.tr.Run(ctx, m, ResetScript(m, cl, e.cfg.Reset))
	if err != nil {
		e.logf("reset of %s/%s (%s) could not be started: %v", m.Label, cl.Name, why, err)
		e.st.counts().addReset(m.Label, cl.Name, trigger, "failure")
		return false
	}
	e.logf("reset of %s/%s started (%s): %s", m.Label, cl.Name, why, strings.TrimSpace(out))
	e.hot = true
	e.machineState(m, cl).Reset = &ResetTrack{At: e.now(), Trigger: trigger}
	return true
}

func (e *Engine) machineState(m *Machine, cl *Cluster) *MachineState {
	key := clusterKey(m.Label, cl.Name)
	ms := e.st.Machines[key]
	if ms == nil {
		ms = &MachineState{}
		e.st.Machines[key] = ms
	}
	return ms
}

// resetProgress: the end of a started reset, as the probe sees it. The reset runs under the zoo lock, so the first probe
// (at least resetSettle after the start) that finds no zoo runner and no zoo lock holder on the cluster ends it: the reset
// succeeded when that probe finds the cluster healthy (health_cmd passes, or there is none), else it failed. Its duration
// is that probe's time minus the start, so it is as exact as the poll interval. A reset that could not be started is
// counted as failed at once (startReset).
func (e *Engine) resetProgress(m *Machine, cl *Cluster, ms *MachineState, p Probe) {
	r := ms.Reset
	if r == nil || p.Runners > 0 || p.Locks > 0 || e.now().Sub(r.At) < resetSettle {
		return
	}
	result := "success"
	if p.Unhealthy {
		result = "failure"
	}
	d := e.now().Sub(r.At)
	e.st.counts().addReset(m.Label, cl.Name, r.Trigger, result)
	e.met.observeReset(m.Label, cl.Name, d.Seconds())
	e.logf("reset of %s/%s (%s) ended after %s: %s", m.Label, cl.Name, r.Trigger, d.Round(time.Second), result)
	ms.Reset = nil
}

func resetNoteDir(stateDir string) string { return filepath.Join(stateDir, "resets") }

// noteManualReset: `zoo-queue reset` started a reset of key at `at`; the controller follows it from there.
func noteManualReset(stateDir, key string, at time.Time) error {
	if err := os.MkdirAll(resetNoteDir(stateDir), 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(resetNoteDir(stateDir), url.PathEscape(key)), []byte(at.UTC().Format(time.RFC3339)), 0o644)
}

// adoptManualReset takes the note of a hand-started reset of this cluster (noteManualReset) and follows that reset.
func (e *Engine) adoptManualReset(m *Machine, cl *Cluster, ms *MachineState) {
	f := filepath.Join(resetNoteDir(e.cfg.StateDir), url.PathEscape(clusterKey(m.Label, cl.Name)))
	b, err := os.ReadFile(f)
	if err != nil {
		return
	}
	_ = os.Remove(f)
	at, err := time.Parse(time.RFC3339, strings.TrimSpace(string(b)))
	if err != nil {
		at = e.now()
	}
	ms.Reset = &ResetTrack{At: at, Trigger: TriggerManual}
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
