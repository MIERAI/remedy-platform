package main

import (
	"context"
	"fmt"
	"path/filepath"
	"time"
)

// Unfetched: the archive of one batch attempt that could not be copied to the controller when the batch ended.
// 2026-12-13: an ssh failure at that moment (exit 255) left seven batches' results on their machines; the tasks were
// done and nothing showed it, until a scoring found runs missing. The batch directory stays on the machine, so the
// controller tries again: one minute after the failure, then doubling up to 30 minutes, without end; status and the
// metrics show what is still not fetched.
type Unfetched struct {
	Job     string    `json:"job"`
	Task    string    `json:"task"`
	Attempt int       `json:"attempt"`
	Batch   string    `json:"batch"`
	Machine string    `json:"machine"`
	Cluster string    `json:"cluster"`
	Since   time.Time `json:"since"`
	Tries   int       `json:"tries"`
	Next    time.Time `json:"next"`
	Err     string    `json:"err"`
}

const (
	unfetchedFirstWait = time.Minute
	unfetchedMaxWait   = 30 * time.Minute
)

func archiveDir(cfg *Config, task string, attempt int) string {
	return filepath.Join(cfg.StateDir, "results", batchSafe.ReplaceAllString(task, "_"), fmt.Sprintf("a%d", attempt))
}

// fetchArchive copies the batch's result files from its machine into dir.
func (e *Engine) fetchArchive(ctx context.Context, m *Machine, cl *Cluster, batch, dir string) error {
	out, err := e.tr.Run(ctx, m, ArchiveScript(cl, batch))
	if err == nil {
		err = ExtractArchive(out, dir)
	}
	return err
}

func (e *Engine) addUnfetched(job string, t *Task, err error) {
	for _, u := range e.st.Unfetched {
		if u.Task == t.ID && u.Attempt == t.Attempt {
			return
		}
	}
	e.st.Unfetched = append(e.st.Unfetched, Unfetched{Job: job, Task: t.ID, Attempt: t.Attempt, Batch: t.Batch, Machine: t.Machine,
		Cluster: t.Cluster, Since: e.now(), Tries: 1, Next: e.now().Add(unfetchedFirstWait), Err: firstLine(err.Error())})
}

// retryUnfetched tries every unfetched archive that is due.
func (e *Engine) retryUnfetched(ctx context.Context) {
	keep := e.st.Unfetched[:0]
	for _, u := range e.st.Unfetched {
		if e.now().Before(u.Next) {
			keep = append(keep, u)
			continue
		}
		m := e.cfg.Machine(u.Machine)
		var cl *Cluster
		if m != nil {
			cl = findCluster(m, u.Cluster)
		}
		var err error
		if cl == nil {
			err = fmt.Errorf("%s/%s is not in the config", u.Machine, u.Cluster)
		} else {
			err = e.fetchArchive(ctx, m, cl, u.Batch, archiveDir(e.cfg, u.Task, u.Attempt))
		}
		if err == nil {
			e.logf("task %s: archive of attempt %d fetched on try %d (%s after the batch ended)", u.Task, u.Attempt, u.Tries+1, fmtDur(e.now().Sub(u.Since).Seconds()))
			continue
		}
		u.Tries++
		u.Err = firstLine(err.Error())
		wait := unfetchedFirstWait << min(u.Tries-1, 5)
		u.Next = e.now().Add(min(wait, unfetchedMaxWait))
		e.logf("task %s: archive of attempt %d still not fetched (try %d): %s; next try %s", u.Task, u.Attempt, u.Tries, u.Err, u.Next.Local().Format("15:04"))
		keep = append(keep, u)
	}
	e.st.Unfetched = keep
}
