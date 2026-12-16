package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Engine is the controller: it watches the machines, starts batches on free clusters, follows them, reruns invalid
// scenarios on the same cluster and keeps the accounting. One goroutine, no shared state: every tick is
// probe -> poll running -> dispatch -> save.
type Engine struct {
	cfg       *Config
	tr        Transport
	st        *State
	ledger    *Ledger
	win       Window
	now       func() time.Time
	logf      func(format string, args ...any)
	scen      func(set string) ([]ScItem, error)
	busy      func(cmd string) bool                      // controller-side busy check (exit 0 = busy)
	pause     func(ctx context.Context, d time.Duration) // the wait before a probe's retry (tests: none)
	idle      map[string]string                          // last idle message per cluster (log once per change)
	stopMk    map[string]bool                            // batches already told to stop
	refOK     map[string]bool                            // machine@ref known to be present
	refWarned map[string]string                          // job -> the edited ref already warned about
	coll      map[string]Collected                       // collect output per machine/cluster/batch, this tick (tasks fed into one batch share it)
	hot       bool                                       // something is going on: the next tick comes after fast_poll_seconds (NextDelay)

	// The config file is re-read when its mtime changes, for its sets only (2026-12-09: a job on a set added after the
	// start was refused with "no scenarios in <scenarios_root>/<set>" until the controller was restarted).
	cfgPath string    // empty = no reload (tests that build a Config in memory)
	cfgMod  time.Time // mtime of the config file last looked at

	met *engineMetrics // durations seen by this process and the published snapshot (metrics.go); never nil
}

func NewEngine(cfg *Config, tr Transport, logf func(string, ...any)) (*Engine, error) {
	win, err := ParseWindow(cfg.Night.Start, cfg.Night.End, cfg.Night.TZ)
	if err != nil {
		return nil, err
	}
	st, err := LoadState(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	led, err := LoadLedger(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	e := &Engine{cfg: cfg, tr: tr, st: st, ledger: led, win: win, now: time.Now, logf: logf,
		idle: map[string]string{}, stopMk: map[string]bool{}, refOK: map[string]bool{}, refWarned: map[string]string{},
		met: newEngineMetrics()}
	e.scen = func(set string) ([]ScItem, error) { return LoadScenarios(cfg.SetSrc(set)) }
	e.pause = func(ctx context.Context, d time.Duration) {
		select {
		case <-ctx.Done():
		case <-time.After(d):
		}
	}
	e.busy = func(cmd string) bool {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return exec.CommandContext(ctx, "bash", "-c", cmd).Run() == nil
	}
	return e, nil
}

// watchConfig makes Tick reload the sets of the config file at path whenever the file changes.
func (e *Engine) watchConfig(path string) {
	e.cfgPath = path
	if fi, err := os.Stat(path); err == nil {
		e.cfgMod = fi.ModTime()
	}
}

// reloadConfig replaces the sets with those of the config file when the file changed since it was last looked at.
// Only the sets are taken: machines, clusters, the night window, the state dir and the rest were the basis of the
// state the controller holds (running batches, probes, the lock), so changing them needs a restart. A config that does
// not load or validate is logged once per mtime and the current one is kept.
func (e *Engine) reloadConfig() {
	if e.cfgPath == "" {
		return
	}
	fi, err := os.Stat(e.cfgPath)
	if err != nil || fi.ModTime().Equal(e.cfgMod) {
		return
	}
	e.cfgMod = fi.ModTime()
	nc, err := LoadConfig(e.cfgPath)
	if err != nil {
		e.logf("config %s changed but is not valid, keeping the one in use: %v", e.cfgPath, err)
		return
	}
	a, b := *e.cfg, *nc
	a.Sets, b.Sets = nil, nil
	if !reflect.DeepEqual(a, b) {
		e.logf("config %s: only sets are reloaded; restart the controller to apply the other changes", e.cfgPath)
	}
	if !reflect.DeepEqual(e.cfg.Sets, nc.Sets) {
		e.cfg.Sets = nc.Sets // e.scen reads e.cfg, so the next Sync plans the new sets
		e.logf("config %s: sets reloaded (%s)", e.cfgPath, strings.Join(sortedKeys(nc.Sets), " "))
	}
}

func clusterKey(m, c string) string { return m + "/" + c }

// Stopping reports the stop request: 0 none, 1 drain (finish at the next chunk boundary, then exit), 2 leave at once.
func (e *Engine) stopping() int {
	if _, err := os.Stat(filepath.Join(e.cfg.StateDir, "STOP-NOWAIT")); err == nil {
		return 2
	}
	if _, err := os.Stat(filepath.Join(e.cfg.StateDir, "STOP")); err == nil {
		return 1
	}
	return 0
}

// Tick is one pass. It returns done=true when the controller should exit (stop finished).
func (e *Engine) Tick(ctx context.Context) (done bool, err error) {
	defer e.tickDone("full", e.tickStart()) // runs after the return values (and the save) are done
	e.reloadConfig()
	e.hot = false
	e.coll = map[string]Collected{}
	jobs, err := LoadJobs(e.cfg.JobsFile)
	if err != nil {
		e.logf("jobs file: %v", err)
	} else {
		before := map[string]string{}
		for id, js := range e.st.Jobs {
			before[id] = js.Refuse
		}
		e.st.Sync(e.cfg, jobs, e.ledger, e.scen)
		for _, j := range jobs {
			// a job keeps the ref it was planned with; an edited ref used to be ignored without a word (2026-12-09)
			if js := e.st.Jobs[j.ID]; js != nil && js.Job.Ref != j.Ref && e.refWarned[j.ID] != j.Ref {
				e.refWarned[j.ID] = j.Ref
				e.logf("job %s: the jobs file says ref %s, the job keeps %s (a job's ref is fixed: add a new job for another ref)", j.ID, short(j.Ref), short(js.Job.Ref))
			}
		}
		for id, js := range e.st.Jobs {
			if js.Refuse != "" && before[id] != js.Refuse {
				e.logf("job %s refused: %s", id, js.Refuse)
			}
		}
	}
	e.cancels(ctx)
	e.retryUnfetched(ctx)
	stop := e.stopping()
	running := 0
	for _, js := range e.st.Jobs {
		for _, t := range js.Tasks {
			if t.Status != TaskRunning {
				continue
			}
			if stop == 1 { // -no-wait leaves the batches alone: a restart adopts them as they are
				e.sendStop(ctx, t)
			}
			if stop == 2 {
				continue
			}
			e.poll(ctx, js, t, stop > 0)
			if t.Status == TaskRunning {
				running++
			}
		}
	}
	if stop > 0 {
		if stop == 2 {
			running = 0
		}
		if running == 0 {
			e.logf("stop: no batch left that this controller must wait for; exiting (running batches end at their next chunk boundary)")
			return true, e.st.Save(e.cfg.StateDir)
		}
		return false, e.st.Save(e.cfg.StateDir)
	}
	e.dispatch(ctx)
	return false, e.st.Save(e.cfg.StateDir)
}

func (e *Engine) sendStop(ctx context.Context, t *Task) {
	if e.stopMk[t.ID] {
		return
	}
	m := e.cfg.Machine(t.Machine)
	cl := findCluster(m, t.Cluster)
	if m == nil || cl == nil {
		return
	}
	if _, err := e.tr.Run(ctx, m, StopScript(cl, t.Batch)); err != nil {
		e.logf("stop marker on %s/%s: %v", t.Machine, t.Cluster, err)
		return
	}
	e.stopMk[t.ID] = true
	e.logf("stop marker set for %s on %s/%s (the batch ends after its current chunk; the cluster is reset by the next run)", t.ID, t.Machine, t.Cluster)
}

func findCluster(m *Machine, name string) *Cluster {
	if m == nil {
		return nil
	}
	for i := range m.Clusters {
		if m.Clusters[i].Name == name {
			return &m.Clusters[i]
		}
	}
	return nil
}

// poll follows a running task; when its batch ended it folds the results in and, if scenarios are invalid and reruns
// are left, starts the rerun on the same cluster.
func (e *Engine) poll(ctx context.Context, js *JobState, t *Task, stopping bool) {
	m := e.cfg.Machine(t.Machine)
	cl := findCluster(m, t.Cluster)
	if cl == nil {
		e.logf("task %s: machine/cluster %s/%s is gone from the config", t.ID, t.Machine, t.Cluster)
		return
	}
	ck := clusterKey(m.Label, cl.Name) + "/" + t.Batch
	c, ok := e.coll[ck]
	if !ok {
		out, err := e.tr.Run(ctx, m, CollectScript(cl, t.Batch))
		if err != nil {
			e.logf("task %s: cannot reach %s: %v (will retry)", t.ID, t.Machine, err)
			return
		}
		if c, err = ParseCollect(out); err != nil {
			e.logf("task %s: %v", t.ID, err)
			return
		}
		if e.coll != nil {
			e.coll[ck] = c
		}
	}
	t.Polled = e.now() // the batch was read just now (a machine that cannot be reached returned above)
	if c.Meta != "" {
		t.Gitops = c.Meta
	}
	if c.RC == "" && c.Alive {
		if c.Feed { // lane-level pull: results are folded as they come and idle lanes get more work
			owner := t.Host == "" // a fed task that finishes here is not the batch's owner
			e.foldEarly(js, t, c)
			if owner && !stopping && e.stopping() == 0 {
				e.feed(ctx, js, t, m, cl, c)
			}
		}
		return
	}
	if c.RC == "" {
		c.RC = "137" // the batch process is gone without writing rc: crashed
		e.logf("task %s: batch process vanished", t.ID)
	}
	if t.Host == "" { // a batch is counted once, by the task that owns it (fed tasks end with it)
		e.st.counts().addBatch(m.Label, cl.Name, exitCode(c.RC))
	}
	if t.Host != "" {
		e.endFed(js, t, c)
		return
	}
	var seen map[string]time.Time
	if c.Feed {
		seen = e.batchSeen(t)
		// the tasks fed into this batch end with it, before this task may start a new batch (and a new record of seen
		// results) on the cluster
		for _, o := range js.Tasks {
			if o != t && o.Status == TaskRunning && o.Host == t.ID && o.Batch == t.Batch {
				e.endFed(js, o, c)
			}
		}
	}
	todo := t.reconcile(c.AttemptResults(t.Cur), seen, !js.Job.Arm.None, js.Job.MaxReruns, e.win)
	delete(e.stopMk, t.ID)
	e.logf("task %s attempt %d finished rc=%s on %s/%s: %d scenario(s) valid, %d to rerun (%s)", t.ID, t.Attempt, c.RC,
		t.Machine, t.Cluster, countStatus(t, ScOK), len(todo), t.Gitops)
	e.archive(ctx, js, t, m, cl)
	t.Fed = nil
	e.release(m, cl)
	if t.Terminal() {
		e.logf("task %s %s", t.ID, t.Status)
		return
	}
	if js.Cancel || js.Job.Disabled {
		// 2026-12-09: a disabled job's killed batch was rerun at once (max_reruns), three times in a row
		t.Status = TaskIncomplete
		e.logf("task %s: job %s, %d scenario(s) not rerun", t.ID, map[bool]string{true: "cancelled", false: "disabled"}[js.Cancel], len(todo))
		return
	}
	if stopping || e.stopping() > 0 {
		e.logf("task %s paused with %d scenario(s) left (resumes on its machine)", t.ID, len(todo))
		return
	}
	e.start(ctx, js, t, m, cl, todo, e.lanesFor(js.Job, m, cl, e.st.Machines[clusterKey(m.Label, cl.Name)]))
}

// endFed settles a task fed into another task's batch when that batch ended: the host archives the batch and reruns
// on its cluster; what is left of this task waits for the next pick (pinned to this machine) or a later feed.
func (e *Engine) endFed(js *JobState, t *Task, c Collected) {
	todo := t.reconcile(c.AttemptResults(t.Cur), e.batchSeen(t), !js.Job.Arm.None, js.Job.MaxReruns, e.win)
	delete(e.stopMk, t.ID)
	e.logf("task %s: batch %s (of %s) ended rc=%s: %d scenario(s) valid, %d left", t.ID, t.Batch, t.Host, c.RC, countStatus(t, ScOK), len(todo))
	t.Host = ""
	if !t.Terminal() && (js.Cancel || js.Job.Disabled) {
		t.Status = TaskIncomplete
	}
}

// archive pulls the batch's result files to the controller (state/results/<task>/aN) and adds a line to results/README.md
// with the refs and commits that were used.
func (e *Engine) archive(ctx context.Context, js *JobState, t *Task, m *Machine, cl *Cluster) {
	dir := archiveDir(e.cfg, t.ID, t.Attempt)
	if err := e.fetchArchive(ctx, m, cl, t.Batch, dir); err != nil {
		e.logf("task %s: archive failed: %v (tried again from the next tick until it is fetched)", t.ID, err)
		e.addUnfetched(js.Job.ID, t, err)
	}
	fed := ""
	if len(t.Fed) > 0 {
		fed = " fed=" + strings.Join(t.Fed, ",") // tasks whose scenarios ran in this batch too (lane-level pull)
	}
	line := fmt.Sprintf("- %s job=%s task=%s attempt=%d machine=%s/%s set=%s arm=%s ref=%s meta=[%s] ids=%d%s out=%s\n", e.now().Format("2006-01-02 15:04"),
		js.Job.ID, t.ID, t.Attempt, m.Label, cl.Name, js.Job.Set, js.Job.Arm.Label(), orDash(js.Job.Ref), t.Gitops, len(t.Order), fed, dir)
	if err := os.MkdirAll(filepath.Join(e.cfg.StateDir, "results"), 0o755); err == nil {
		if f, err := os.OpenFile(filepath.Join(e.cfg.StateDir, "results", "README.md"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
			_, _ = f.WriteString(line)
			f.Close()
		}
	}
}

func orDash(s string) string {
	if s == "" {
		return "machine-repo"
	}
	return s
}

func countStatus(t *Task, s string) int {
	n := 0
	for _, sc := range t.Scenarios {
		if sc.Status == s {
			n++
		}
	}
	return n
}

func (e *Engine) lanesFor(j Job, m *Machine, cl *Cluster, ms *MachineState) int {
	l := min(j.Lanes, cl.Lanes)
	if l > 1 && m.Guard.Lane2FreeMemMB > 0 && ms != nil && ms.FreeMB < m.Guard.Lane2FreeMemMB {
		l = 1
	}
	return max(l, 1)
}

var batchSafe = regexp.MustCompile(`[^A-Za-z0-9._-]`)

func (e *Engine) start(ctx context.Context, js *JobState, t *Task, m *Machine, cl *Cluster, ids []string, lanes int) bool {
	if d, ok := e.cfg.Sets[js.Job.Set]; ok && d.Blind {
		if err := e.ledger.Claim(js.Job.Set, js.Job.ID, e.now()); err != nil {
			js.Refuse = err.Error()
			e.logf("job %s refused: %v", js.Job.ID, err)
			return false
		}
	}
	if !e.ensureRef(ctx, m, js.Job.Ref) {
		return false
	}
	// a feed batch whose lanes have all waited this long without a new line ends by itself (the controller is gone)
	p := Plan{Job: js.Job, Task: t, Machine: m, Cluster: cl, IDs: ids, Lanes: lanes, FeedIdleSec: max(180, 3*e.cfg.PollSeconds)}
	p.Batch = batchSafe.ReplaceAllString(fmt.Sprintf("%s-r%ds%d-a%d", js.Job.ID, t.Repeat, t.Shard, t.Attempt+1), "_")
	if d, ok := e.cfg.Sets[js.Job.Set]; ok && d.Src != "" {
		p.SetDir = expandHome(d.Src)
	}
	if js.Job.Knowledge != "" {
		p.KnowledgeDir = expandHome(js.Job.Knowledge)
	}
	sc, err := p.LaunchScript()
	if err != nil {
		e.logf("task %s: %v", t.ID, err)
		return false
	}
	if out, err := e.tr.Run(ctx, m, sc); err != nil || !strings.Contains(out, "started") {
		e.logf("task %s: launch on %s/%s failed: %v %s", t.ID, m.Label, cl.Name, err, strings.TrimSpace(out))
		return false
	}
	t.Attempt++
	t.Batch, t.Machine, t.Cluster, t.Cur, t.Status = p.Batch, m.Label, cl.Name, ids, TaskRunning
	t.Host, t.Fed, t.Seen = "", nil, nil
	if t.Started.IsZero() {
		t.Started = e.now()
	}
	e.st.Pins[pinKey(js.Job, t)] = m.Label
	e.logf("task %s attempt %d started on %s/%s: %d scenario(s), lanes=%d, arm=%s, window class now=%s", t.ID, t.Attempt, m.Label, cl.Name,
		len(ids), lanes, js.Job.Arm.Label(), e.windowNow())
	return true
}

func (e *Engine) windowNow() string {
	if e.win.Contains(e.now()) {
		return "night"
	}
	return "day"
}

// probeRetryWait: the wait before the second try of a failed probe.
const probeRetryWait = 5 * time.Second

// probeRetryIfFaster: only a probe that failed faster than this is tried again (ssh's ConnectTimeout is 15 s).
const probeRetryIfFaster = 10 * time.Second

// runProbe: one probe of the cluster, parsed.
func (e *Engine) runProbe(ctx context.Context, m *Machine, cl *Cluster) (Probe, error) {
	out, err := e.tr.Run(ctx, m, probeScript(cl, e.cfg.ProbeDetails))
	if err != nil {
		return Probe{}, err
	}
	return ParseProbe(out)
}

// probe updates the machine snapshot of one free-of-own-work cluster.
func (e *Engine) probe(ctx context.Context, m *Machine, cl *Cluster) *MachineState {
	key := clusterKey(m.Label, cl.Name)
	ms := e.st.Machines[key]
	if ms == nil {
		ms = &MachineState{}
		e.st.Machines[key] = ms
	}
	ms.At, ms.Task = e.now(), ""
	defer func(t0 time.Time) { ms.ProbeSec = e.now().Sub(t0).Seconds() }(ms.At) // probe, heal and auto reset of this cluster
	e.adoptManualReset(m, cl, ms)
	t0 := e.now()
	p, err := e.runProbe(ctx, m, cl)
	// the controller itself is stopping (its context is cancelled): the probe was cut off, the cluster was not
	// unreachable. Keep the last state; no retry, no log line, no metric change (2026-12-13: every restart logged all
	// remote clusters "unreachable" for a moment)
	if err != nil && ctx.Err() != nil {
		return ms
	}
	// a failure that passes at once (2026-12-13: a cluster failed two probes in under a second each, ssh up) is not
	// "unreachable": one more try. Not after a slow failure (a machine that is off: ssh waits its connect timeout,
	// and a second try would double every probe round while it is off)
	if err != nil && e.now().Sub(t0) < probeRetryIfFaster {
		e.logf("probe of %s/%s failed (%s), retrying in %s", m.Label, cl.Name, firstLine(err.Error()), probeRetryWait)
		e.pause(ctx, probeRetryWait)
		p, err = e.runProbe(ctx, m, cl)
		if err != nil && ctx.Err() != nil {
			return ms
		}
	}
	if err != nil {
		why := "unreachable: " + firstLine(err.Error())
		if ms.State != StUnreachable || ms.Reason != why { // the reason was only in the state, overwritten by the next probe
			e.logf("%s/%s unreachable (failed twice): %s", m.Label, cl.Name, firstLine(err.Error()))
		}
		ms.Free, ms.Quiet, ms.Reason, ms.State = false, 0, why, StUnreachable
		ms.Details = nil // not known while the machine does not answer
		return ms
	}
	if ms.State == StUnreachable {
		e.logf("%s/%s reachable again", m.Label, cl.Name)
	}
	busyLocal := cl.BusyLocal != "" && e.busy(cl.BusyLocal)
	free, class, why := judge(p, m.Guard, busyLocal)
	ms.FreeMB, ms.Load, ms.Free, ms.Reason, ms.State = p.FreeMB, p.Load, free, why, class
	ms.ProbeOK, ms.LoadOK = e.now(), p.LoadOK
	ms.Details = nil
	if p.Details {
		ms.Details = &ProbeDetails{APIOK: p.APIOK, Leases: p.Leases, FinishedPods: p.FinishedPods}
	}
	e.resetProgress(m, cl, ms, p)
	e.heal(ctx, m, cl, p, busyLocal)
	e.autoReset(ctx, m, cl, ms, p, busyLocal)
	if free {
		if ms.Quiet == 0 || ms.FreeSince.IsZero() {
			ms.FreeSince = e.now()
		}
		ms.Quiet++
	} else {
		ms.Quiet, ms.FreeSince = 0, time.Time{}
	}
	return ms
}

// heal: an idle cluster whose probe found a stray lock holder or a bad rule gets HealScript at once (it is cheap and keeps
// the cluster from being handed a batch that cannot start). The probe only reports these when nothing runs there.
func (e *Engine) heal(ctx context.Context, m *Machine, cl *Cluster, p Probe, busyLocal bool) {
	if (p.Stray == "" && p.BadRules == "") || p.Runners > 0 || p.Locks > 0 || p.BusyCmd || busyLocal || p.Hold {
		return
	}
	out, err := e.tr.Run(ctx, m, HealScript(cl))
	if err != nil {
		e.logf("heal of %s/%s failed: %v", m.Label, cl.Name, err)
		return
	}
	e.logf("heal of %s/%s (stray=%q bad_rules=%q): %s", m.Label, cl.Name, p.Stray, p.BadRules, strings.TrimSpace(out))
}

// autoReset: see Config.AutoReset. Only a cluster nothing is running on (no runner, no zoo lock, no external driver, no
// hold file) and that is unhealthy is counted; the reset is the queue's own (startReset).
func (e *Engine) autoReset(ctx context.Context, m *Machine, cl *Cluster, ms *MachineState, p Probe, busyLocal bool) {
	idle := p.Runners == 0 && p.Locks == 0 && !p.BusyCmd && !busyLocal && !p.Hold
	if !p.Unhealthy || !idle {
		if ms.UnhealthyRun > 0 {
			ms.UnhealthyRunLast = ms.UnhealthyRun
		}
		ms.Unhealthy, ms.UnhealthyRun = 0, 0
		return
	}
	ms.Unhealthy++
	ms.UnhealthyRun++
	ar := e.cfg.AutoReset
	if ar.UnhealthyProbes <= 0 || ms.Unhealthy < ar.UnhealthyProbes {
		return
	}
	if !ms.AutoResetAt.IsZero() && e.now().Sub(ms.AutoResetAt) < ar.minInterval() {
		return
	}
	why := fmt.Sprintf("unhealthy in %d probes in a row: %s", ms.Unhealthy, p.Why)
	if e.startReset(ctx, m, cl, TriggerAuto, why) {
		ms.AutoResetAt, ms.Unhealthy = e.now(), 0
		ms.Reason = "auto reset started (" + why + ")"
	}
}

// quietEnough: the cluster was free in quiet_probes probes in a row and for quiet_seconds.
func (e *Engine) quietEnough(ms *MachineState) bool {
	return ms.Free && ms.Quiet >= e.cfg.quietProbes() && !ms.FreeSince.IsZero() && e.now().Sub(ms.FreeSince) >= e.cfg.quietSeconds()
}

// release: this controller's batch on the cluster just ended. Nothing else could have run on it meanwhile (the batch
// held the zoo lock), so the next dispatch needs handoff_probes free probe(s) instead of the whole quiet window.
func (e *Engine) release(m *Machine, cl *Cluster) {
	key := clusterKey(m.Label, cl.Name)
	ms := e.st.Machines[key]
	if ms == nil {
		ms = &MachineState{}
		e.st.Machines[key] = ms
	}
	ms.Task, ms.Free, ms.State = "", false, "" // not known until the next probe
	ms.Quiet = e.cfg.quietProbes() - e.cfg.handoffProbes()
	ms.FreeSince = e.now().Add(-e.cfg.quietSeconds())
	e.hot = true
}

// hasRunning: a batch of this controller is running somewhere.
func (e *Engine) hasRunning() bool {
	for _, js := range e.st.Jobs {
		for _, t := range js.Tasks {
			if t.Status == TaskRunning {
				return true
			}
		}
	}
	return false
}

// TickLight looks at the running batches only: no jobs file, no probe of the other clusters, no dispatch. A batch
// that ended is folded in and its cluster released as in a full tick, and hot asks for the full tick right away (the
// freed cluster may take the next task). A stop request is left to the full tick.
func (e *Engine) TickLight(ctx context.Context) (hot bool, err error) {
	defer e.tickDone("light", e.tickStart())
	e.hot = false
	e.coll = map[string]Collected{}
	if e.stopping() != 0 {
		return true, nil
	}
	for _, js := range e.st.Jobs {
		for _, t := range js.Tasks {
			if t.Status == TaskRunning {
				e.poll(ctx, js, t, false)
			}
		}
	}
	return e.hot, e.st.Save(e.cfg.StateDir)
}

// NextDelay: how long the controller sleeps before the next tick (it also wakes at once, see wake.go).
func (e *Engine) NextDelay() time.Duration {
	if e.hot {
		return e.cfg.fastPoll()
	}
	return time.Duration(max(e.cfg.PollSeconds, 1)) * time.Second
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	if len(s) > 160 {
		s = s[:160]
	}
	return s
}

// dispatch gives every free, quiet cluster the best eligible task. One start per machine per tick (the memory guard is
// re-read on the next probe).
func (e *Engine) dispatch(ctx context.Context) {
	for i := range e.cfg.Machines {
		m := &e.cfg.Machines[i]
		started := false
		for j := range m.Clusters {
			cl := &m.Clusters[j]
			key := clusterKey(m.Label, cl.Name)
			if own := e.ownTask(m.Label, cl.Name); own != nil {
				if ms := e.st.Machines[key]; ms != nil {
					ms.Task, ms.Free, ms.Quiet, ms.Reason = own.ID, false, 0, "running queue task"
				} else {
					e.st.Machines[key] = &MachineState{Task: own.ID, Reason: "running queue task", At: e.now()}
				}
				continue
			}
			ms := e.probe(ctx, m, cl)
			if !ms.Free || started {
				continue
			}
			if !e.quietEnough(ms) {
				if _, t, _ := e.pick(m, cl); t != nil {
					e.hot = true // a task waits for this cluster to become quiet: look again soon
				}
				continue
			}
			js, t, why := e.pick(m, cl)
			if t == nil {
				if e.idle[key] != why {
					e.idle[key] = why
					e.logf("%s idle: %s", key, why)
				}
				continue
			}
			delete(e.idle, key)
			if e.start(ctx, js, t, m, cl, t.Todo(), e.lanesFor(js.Job, m, cl, ms)) {
				started, ms.Quiet, ms.Free, ms.FreeSince = true, 0, false, time.Time{}
				e.hot = true
			}
		}
	}
}

func (e *Engine) ownTask(machine, cluster string) *Task {
	for _, js := range e.st.Jobs {
		for _, t := range js.Tasks {
			if t.Status == TaskRunning && t.Machine == machine && t.Cluster == cluster {
				return t
			}
		}
	}
	return nil
}

// pick chooses the next task for a free cluster: lowest priority number first, then jobs-file order, then repeat/shard.
// window: night jobs only inside the night window; if only night jobs are left by day, the cluster idles (logged).
func (e *Engine) pick(m *Machine, cl *Cluster) (*JobState, *Task, string) {
	ids := make([]string, 0, len(e.st.Jobs))
	for id := range e.st.Jobs {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(a, b int) bool {
		ja, jb := e.st.Jobs[ids[a]], e.st.Jobs[ids[b]]
		if ja.Job.Priority != jb.Job.Priority {
			return ja.Job.Priority < jb.Job.Priority
		}
		return ja.Seq < jb.Seq
	})
	inNight := e.win.Contains(e.now())
	waitNight, other, pinned := 0, 0, 0
	for _, id := range ids {
		js := e.st.Jobs[id]
		if js.Refuse != "" || js.Job.Disabled || js.Cancel {
			continue
		}
		deps := true
		for _, d := range js.Job.DependsOn {
			if dj := e.st.Jobs[d]; dj == nil || !dj.JobDone() {
				deps = false
			}
		}
		if !deps {
			continue
		}
		for _, t := range js.Tasks {
			if t.Status != TaskPending || len(t.Todo()) == 0 {
				continue
			}
			if !e.eligibleHere(js.Job, m, cl) {
				other++
				continue
			}
			if p, ok := e.st.Pins[pinKey(js.Job, t)]; ok && p != m.Label {
				pinned++
				continue
			}
			if js.Job.Window == "night" && !inNight {
				waitNight++
				continue
			}
			return js, t, ""
		}
	}
	return nil, nil, fmt.Sprintf("nothing to take (night-only tasks waiting for the window: %d, pinned to another machine: %d, not runnable here: %d)", waitNight, pinned, other)
}

// eligibleHere: the machine may run the job (allow-list, key for a model arm, nomodel config for arm none).
func (e *Engine) eligibleHere(j Job, m *Machine, cl *Cluster) bool {
	// one code ref per machine at a time (unless the machine says its clusters are independent): a second cluster of the
	// machine only joins a run of the same ref
	for _, js := range e.st.Jobs {
		for _, t := range js.Tasks {
			if !m.SharedRefs && t.Status == TaskRunning && t.Machine == m.Label && js.Job.Ref != j.Ref {
				return false
			}
		}
	}
	return fits(j, m, cl)
}

// fits: the job's allow-lists, and a key (model arm) or a no-model config (arm none) on the machine / cluster.
func fits(j Job, m *Machine, cl *Cluster) bool {
	if len(j.Machines) > 0 {
		ok := false
		for _, x := range j.Machines {
			ok = ok || x == m.Label
		}
		if !ok {
			return false
		}
	}
	if len(j.Clusters) > 0 {
		ok := false
		for _, x := range j.Clusters {
			ok = ok || x == clusterKey(m.Label, cl.Name)
		}
		if !ok {
			return false
		}
	}
	if j.Arm.None {
		return cl.NoModelConfig != ""
	}
	_, has := m.Keys[j.Arm.Key]
	return has
}

// pinKey: tasks with the same comparison unit and the same shard stay on one machine (repeats, on/off pairs); the
// different shards of one pass may run on different machines.
func pinKey(j Job, t *Task) string { return fmt.Sprintf("%s#%d", j.Unit, t.Shard) }
