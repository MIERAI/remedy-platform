package main

// Fetching the archive of a finished batch again (2026-12-11): the archive of a batch is taken when its task ends, with
// what the archive script selects at that time. When that selection was too narrow (the AI run records were left out)
// the batch directories are still on their machines, and this takes the archive again, over the one that is there.

import (
	"context"
	"fmt"
	"path/filepath"
)

// Rearchive archives again every finished task of the job that owns its batch (a task fed into another task's batch
// has its results in the host's). It returns how many it fetched and how many failed; a failure is logged and the
// rest goes on (a machine that is off does not stop the others).
func (e *Engine) Rearchive(ctx context.Context, jobID string) (done, failed int, err error) {
	js := e.st.Jobs[jobID]
	if js == nil {
		return 0, 0, fmt.Errorf("no job %q in the state", jobID)
	}
	for _, t := range js.Tasks {
		if !t.Terminal() || t.Host != "" || t.Batch == "" {
			continue
		}
		m := e.cfg.Machine(t.Machine)
		cl := findCluster(m, t.Cluster)
		if cl == nil {
			e.logf("rearchive %s: %s/%s is not in the config", t.ID, t.Machine, t.Cluster)
			failed++
			continue
		}
		dir := filepath.Join(e.cfg.StateDir, "results", batchSafe.ReplaceAllString(t.ID, "_"), fmt.Sprintf("a%d", t.Attempt))
		out, rerr := e.tr.Run(ctx, m, ArchiveScript(cl, t.Batch))
		if rerr == nil {
			rerr = ExtractArchive(out, dir)
		}
		if rerr != nil {
			e.logf("rearchive %s: %v", t.ID, rerr)
			failed++
			continue
		}
		done++
	}
	return done, failed, nil
}
