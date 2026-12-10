package main

import (
	"context"
	"slices"
	"strings"
	"time"
)

// Lane-level pull (2026-12-09). A batch whose runner reads a feed file (batch.sh: ZOO_FEED_FILE=$B/feed) keeps its free
// lanes waiting instead of ending its list: each tick the controller appends pending scenarios of the SAME job (same
// ref / arm / set / env, so the running batch can run them) to the feed, also of other tasks and reruns of invalid
// ones. Before, a lane idled once its batch's list was empty and a cluster's second lane idled until the batch ended:
// 13 lanes on 7 clusters did ~13 scenarios an hour with scenarios of 5-40 minutes.
//
// Accounting: a task fed into another task's batch (the host) becomes running there (Host = the host's id, Batch /
// Machine / Cluster of the host, Cur = the fed ids). The results of a feed batch are folded per scenario as soon as
// results.json has them; a fed task finishes when its last scenario is folded, while the batch lives on. The host owns
// the batch: it stays running until the batch ends, then archives it and reruns what is left as before. When the job
// has nothing eligible left (or a job with a better priority waits for the cluster) the host writes END and the batch
// ends, which frees the cluster for other jobs.

// foldEarly folds the scenarios of t's current run that the (still running) feed batch has results for.
func (e *Engine) foldEarly(js *JobState, t *Task, c Collected) {
	seen := e.batchSeen(t)
	res := c.AttemptResults(t.Cur)
	var keep, folded []string
	for _, id := range t.Cur {
		if r := res[id]; r.Present && !stale(seen, id, r) {
			t.fold(id, r, seen, !js.Job.Arm.None, js.Job.MaxReruns, e.win)
			folded = append(folded, id)
		} else {
			keep = append(keep, id)
		}
	}
	if len(folded) == 0 {
		return
	}
	t.Cur = keep
	e.logf("task %s: %s folded from batch %s (%d left in it)", t.ID, strings.Join(folded, " "), t.Batch, len(keep))
	if t.Host == "" || len(keep) > 0 {
		return // the host task stays running while its batch lives
	}
	todo := t.settle()
	t.Host = ""
	if t.Terminal() {
		e.logf("task %s %s (ran in batch %s)", t.ID, t.Status, t.Batch)
	} else {
		e.logf("task %s: %d scenario(s) to rerun", t.ID, len(todo))
	}
}

// batchSeen: the record of results folded from t's batch, kept on the task that owns the batch.
func (e *Engine) batchSeen(t *Task) map[string]time.Time {
	h := t
	if t.Host != "" {
		if ht := findTask(e.st, t.Host); ht != nil && ht.Batch == t.Batch {
			h = ht
		}
	}
	if h.Seen == nil {
		h.Seen = map[string]time.Time{}
	}
	return h.Seen
}

type feedPick struct {
	t  *Task
	id string
}

// feed gives the idle lanes of host's batch more scenarios of its job, or ends the batch with END.
func (e *Engine) feed(ctx context.Context, js *JobState, host *Task, m *Machine, cl *Cluster, c Collected) {
	if c.FeedEnd || c.Idle <= 0 {
		return
	}
	free := c.Idle - c.Unconsumed()
	if free <= 0 {
		return // what was appended is not taken yet
	}
	var picks []feedPick
	why := ""
	switch {
	case js.Cancel || js.Job.Disabled || js.Refuse != "":
		why = "job cancelled / disabled / refused"
	case e.betterWaiting(js, m, cl):
		why = "a job with a better priority waits for this cluster"
	default:
		picks = e.feedPicks(js, host, m, cl, free, free >= c.Lanes)
		if len(picks) == 0 {
			if c.Idle < c.Lanes || c.Unconsumed() > 0 {
				return // a lane still runs: a scenario of it may come back invalid and be rerun here
			}
			why = "nothing of the job left to run here"
		}
	}
	lines := []string{"END"}
	if why == "" {
		lines = lines[:0]
		for _, p := range picks {
			lines = append(lines, p.id)
		}
	}
	if out, err := e.tr.Run(ctx, m, FeedScript(cl, host.Batch, lines)); err != nil || !strings.Contains(out, "fed") {
		e.logf("task %s: feeding batch %s failed: %v %s", host.ID, host.Batch, err, strings.TrimSpace(out))
		return
	}
	if why != "" {
		e.logf("task %s: END written to batch %s on %s/%s (%s)", host.ID, host.Batch, m.Label, cl.Name, why)
		return
	}
	for _, p := range picks {
		t := p.t
		if t.Status != TaskRunning {
			t.Attempt++
			t.Status, t.Batch, t.Machine, t.Cluster, t.Host = TaskRunning, host.Batch, m.Label, cl.Name, host.ID
			if t.Started.IsZero() {
				t.Started = e.now()
			}
			e.st.Pins[pinKey(js.Job, t)] = m.Label
		}
		t.Cur = append(t.Cur, p.id)
		if t != host && !slices.Contains(host.Fed, t.ID) {
			host.Fed = append(host.Fed, t.ID)
		}
		e.logf("task %s: %s fed to batch %s on %s/%s (idle lanes %d)", t.ID, p.id, host.Batch, m.Label, cl.Name, c.Idle)
	}
}

// feedPicks: up to n scenarios of js that host's batch may run (allIdle: every lane of it is idle): first what is left of the tasks already in the batch
// (reruns of invalid scenarios), then pending tasks of the job whose comparison unit is not pinned elsewhere. The
// window, the dependencies and the cluster's eligibility apply as for a new task (pick).
func (e *Engine) feedPicks(js *JobState, host *Task, m *Machine, cl *Cluster, n int, allIdle bool) []feedPick {
	if js.Job.Window == "night" && !e.win.Contains(e.now()) {
		return nil
	}
	if !e.depsDone(js) || !e.eligibleHere(js.Job, m, cl) {
		return nil
	}
	// an id in flight in this batch (any task's Cur) is not fed again: results.json holds one result per id, so two
	// runs of one id at once (the same shard of two repeats) could not be told apart
	inBatch := func(t *Task) bool {
		return t.Status == TaskRunning && t.Batch == host.Batch && t.Machine == m.Label && t.Cluster == cl.Name
	}
	busy := map[string]bool{}
	for _, t := range js.Tasks {
		if inBatch(t) {
			for _, id := range t.Cur {
				busy[id] = true
			}
		}
	}
	// an id that already ran in this batch is not fed again either: the runner keeps one result directory per id in a
	// batch, so a second run (a repeat, a rerun) overwrote the first one's incidents and timeline (2026-12-09: the
	// two repeats of a control in one batch left only the second). It runs in a new batch instead (its own directory).
	for id := range e.batchSeen(host) {
		busy[id] = true
	}
	// exclusive scenarios hold every lane of the batch: nothing is fed next to one in flight (2026-12-09: a scenario
	// fed beside a running exclusive one waited 35 minutes while other clusters were idle), and one is fed only to a
	// batch with every lane idle (fed into a busy batch it holds the freed lane until the others drain)
	excl := e.exclusiveIDs(js.Job.Set)
	for _, t := range js.Tasks {
		if inBatch(t) {
			for _, id := range t.Cur {
				if excl[id] {
					return nil
				}
			}
		}
	}
	var out []feedPick
	take := func(t *Task) {
		for _, id := range t.Todo() {
			if len(out) >= n || busy[id] {
				continue
			}
			if excl[id] {
				if !allIdle || len(out) > 0 {
					continue
				}
				busy[id] = true
				out = append(out, feedPick{t, id})
				n = len(out) // nothing beside it
				continue
			}
			busy[id] = true
			out = append(out, feedPick{t, id})
		}
	}
	for _, t := range js.Tasks {
		if inBatch(t) {
			take(t)
		}
	}
	for _, t := range js.Tasks {
		if t.Status != TaskPending {
			continue
		}
		if p, ok := e.st.Pins[pinKey(js.Job, t)]; ok && p != m.Label {
			continue
		}
		take(t)
	}
	return out
}

// exclusiveIDs: the exclusive scenarios of a set (none when the set cannot be read).
func (e *Engine) exclusiveIDs(set string) map[string]bool {
	out := map[string]bool{}
	if e.scen == nil {
		return out
	}
	items, err := e.scen(set)
	if err != nil {
		return out
	}
	for _, it := range items {
		if it.Exclusive {
			out[it.ID] = true
		}
	}
	return out
}

func (e *Engine) depsDone(js *JobState) bool {
	for _, d := range js.Job.DependsOn {
		if dj := e.st.Jobs[d]; dj == nil || !dj.JobDone() {
			return false
		}
	}
	return true
}

// betterWaiting: another job with a better (smaller) priority has a task that could start on this cluster once the
// batch ends. The one-ref-per-machine rule is left out: the batch holding the machine is what keeps that job out.
func (e *Engine) betterWaiting(js *JobState, m *Machine, cl *Cluster) bool {
	inNight := e.win.Contains(e.now())
	for _, o := range e.st.Jobs {
		if o == js || o.Job.Priority >= js.Job.Priority || o.Refuse != "" || o.Job.Disabled || o.Cancel || !e.depsDone(o) {
			continue
		}
		if o.Job.Window == "night" && !inNight || !fits(o.Job, m, cl) {
			continue
		}
		for _, t := range o.Tasks {
			if t.Status != TaskPending || len(t.Todo()) == 0 {
				continue
			}
			if p, ok := e.st.Pins[pinKey(o.Job, t)]; ok && p != m.Label {
				continue
			}
			return true
		}
	}
	return false
}
