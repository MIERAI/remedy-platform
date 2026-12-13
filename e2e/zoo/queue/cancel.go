package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Cancel. `zoo-queue cancel JOB` drops a request file in the state dir; the controller kills the job's running
// batches (the batch, its zoo run and the runner: the cluster is left as it is and the next batch's reset cleans it)
// and never starts the job again, reruns included. 2026-12-09: a batch known to be invalid could only be waited for
// (up to 40 minutes) or killed by hand, and a killed batch was rerun at once, up to max_reruns times.

func cancelDir(stateDir string) string { return filepath.Join(stateDir, "cancel") }

func RequestCancel(stateDir, job string) error {
	if job == "" || strings.ContainsAny(job, "/\\") {
		return fmt.Errorf("bad job id %q", job)
	}
	if err := os.MkdirAll(cancelDir(stateDir), 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(cancelDir(stateDir), job), nil, 0o644)
}

// KillScript sets the batch's stop marker and terminates its process tree (run.sh, zoo.sh, the runner and children).
func KillScript(cl *Cluster, batch string) string {
	return fmt.Sprintf(`B="$(x %s)/queue/%s"; touch "$B/stop"
kt() { local c; for c in $(pgrep -P "$1" 2>/dev/null); do kt "$c"; done; kill -TERM "$1" 2>/dev/null; }
[ -f "$B/pid" ] && kt "$(cat "$B/pid")"; echo killed
`, shq(cl.WorkDir), batch)
}

// cancels handles the request files: the job is marked cancelled (kept in the state), its running batches killed.
func (e *Engine) cancels(ctx context.Context) {
	ents, err := os.ReadDir(cancelDir(e.cfg.StateDir))
	if err != nil {
		return
	}
	for _, en := range ents {
		id := en.Name()
		js := e.st.Jobs[id]
		if js == nil {
			e.logf("cancel %s: no such job", id)
			os.Remove(filepath.Join(cancelDir(e.cfg.StateDir), id))
			continue
		}
		js.Cancel = true
		ok := true
		for _, t := range js.Tasks {
			if t.Status != TaskRunning {
				continue
			}
			m := e.cfg.Machine(t.Machine)
			cl := findCluster(m, t.Cluster)
			if cl == nil {
				continue
			}
			if out, err := e.tr.Run(ctx, m, KillScript(cl, t.Batch)); err != nil || !strings.Contains(out, "killed") {
				e.logf("cancel %s: killing %s on %s/%s failed: %v (retried next tick)", id, t.ID, t.Machine, t.Cluster, err)
				ok = false
				continue
			}
			e.logf("cancel %s: batch of %s on %s/%s killed", id, t.ID, t.Machine, t.Cluster)
			// the killed batch leaves its fault in the cluster: reset it now, not at the next batch's start
			e.startReset(ctx, m, cl, TriggerCancel, "after the cancel of "+id)
		}
		if ok {
			os.Remove(filepath.Join(cancelDir(e.cfg.StateDir), id))
			e.logf("job %s cancelled", id)
		}
	}
}
