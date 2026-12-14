package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// Task statuses. A task is one (job, repeat, shard): the unit that occupies one cluster.
const (
	TaskPending    = "pending"
	TaskRunning    = "running"
	TaskDone       = "done"       // every scenario has a valid result
	TaskIncomplete = "incomplete" // terminal, some scenario stayed invalid after its reruns
)

// Scenario statuses inside a task.
const (
	ScPending      = "pending"
	ScOK           = "ok"
	ScInvalid      = "invalid" // invalid, will be rerun
	ScFinalInvalid = "final_invalid"
)

type State struct {
	Jobs     map[string]*JobState     `json:"jobs"`
	Pins     map[string]string        `json:"pins"`     // comparison unit -> machine label
	Machines map[string]*MachineState `json:"machines"` // last probe, key machine/cluster
	Updated  time.Time                `json:"updated"`
	// Counts: event counters kept with the state so the metrics (metrics.go) survive a controller restart.
	Counts *Counts `json:"counts,omitempty"`
	// Unfetched: batch archives that could not be copied to the controller when their batch ended (archive.go); the
	// controller tries them again until they are fetched.
	Unfetched []Unfetched `json:"unfetched,omitempty"`
}

// Counts: what the controller saw happen, by label set (metrics.go). Kept in the state, so they only grow.
type Counts struct {
	Resets  []ResetCount `json:"resets,omitempty"`
	Batches []BatchCount `json:"batches,omitempty"`
}

// ResetCount: resets of one cluster by trigger (auto | cancel | manual) and result (success | failure).
type ResetCount struct {
	Machine string `json:"machine"`
	Cluster string `json:"cluster"`
	Trigger string `json:"trigger"`
	Result  string `json:"result"`
	N       int    `json:"n"`
}

// BatchCount: batches of this controller that ended on one cluster with exit code Code.
type BatchCount struct {
	Machine string `json:"machine"`
	Cluster string `json:"cluster"`
	Code    string `json:"code"`
	N       int    `json:"n"`
}

func (s *State) counts() *Counts {
	if s.Counts == nil {
		s.Counts = &Counts{}
	}
	return s.Counts
}

func (c *Counts) addReset(machine, cluster, trigger, result string) {
	for i := range c.Resets {
		r := &c.Resets[i]
		if r.Machine == machine && r.Cluster == cluster && r.Trigger == trigger && r.Result == result {
			r.N++
			return
		}
	}
	c.Resets = append(c.Resets, ResetCount{machine, cluster, trigger, result, 1})
}

func (c *Counts) addBatch(machine, cluster, code string) {
	for i := range c.Batches {
		b := &c.Batches[i]
		if b.Machine == machine && b.Cluster == cluster && b.Code == code {
			b.N++
			return
		}
	}
	c.Batches = append(c.Batches, BatchCount{machine, cluster, code, 1})
}

type JobState struct {
	Seq    int     `json:"seq"` // position in the jobs file when first seen (tie-break after priority)
	Job    Job     `json:"job"`
	Refuse string  `json:"refused,omitempty"`   // why the job can never run
	Cancel bool    `json:"cancelled,omitempty"` // zoo-queue cancel: running batches killed, nothing started again
	Tasks  []*Task `json:"tasks"`
}

type Task struct {
	ID        string              `json:"id"` // job#repeat#shard
	Job       string              `json:"job"`
	Repeat    int                 `json:"repeat"`
	Shard     int                 `json:"shard"`
	Status    string              `json:"status"`
	Machine   string              `json:"machine,omitempty"`
	Cluster   string              `json:"cluster,omitempty"`
	Attempt   int                 `json:"attempt"` // batches started so far
	Batch     string              `json:"batch,omitempty"`
	Order     []string            `json:"order"`
	Scenarios map[string]*ScState `json:"scenarios"`
	Started   time.Time           `json:"started,omitempty"`
	Ended     time.Time           `json:"ended,omitempty"`
	Gitops    string              `json:"gitops,omitempty"` // gitops head / commit count after the per-batch reset (last batch)
	Cur       []string            `json:"cur,omitempty"`    // scenario ids of the running batch not folded yet
	Polled    time.Time           `json:"polled,omitempty"` // the last time the controller reached the machine and read this task's batch (status shows a running task as STALE when it is old)
	// lane-level pull (2026-12-09): a task whose scenarios were fed into another task's batch runs in that batch;
	// Host is that task's id (empty = the task owns its batch). Fed: the tasks fed into this task's current batch.
	// Seen (host only): per scenario id, the start of the result last folded from the current batch, by any task. A
	// feed batch can run an id again (a rerun, or another repeat of the same shard); results.json keeps one result per
	// id, so until the new run reports, the batch still shows the earlier one.
	Host string               `json:"host,omitempty"`
	Fed  []string             `json:"fed,omitempty"`
	Seen map[string]time.Time `json:"batch_seen,omitempty"`
}

type ScState struct {
	Status    string    `json:"status"`
	Attempts  int       `json:"attempts"`
	Reasons   []string  `json:"reasons,omitempty"` // why earlier attempts were invalid
	TokensIn  int       `json:"tokens_in"`         // of the valid run
	TokensOut int       `json:"tokens_out"`
	Calls     int       `json:"calls"`
	WastedIn  int       `json:"wasted_in"` // tokens spent on invalid attempts
	WastedOut int       `json:"wasted_out"`
	WallSec   float64   `json:"wall_s"`     // of the valid run
	WallAll   float64   `json:"wall_all_s"` // all attempts
	Started   time.Time `json:"started,omitempty"`
	NightSec  float64   `json:"night_s"`
	Window    string    `json:"window,omitempty"` // night | day | mixed
	Model     string    `json:"model,omitempty"`
	Machine   string    `json:"machine,omitempty"`
}

type MachineState struct {
	At    time.Time `json:"at"`
	Free  bool      `json:"free"`
	Quiet int       `json:"quiet"`
	// FreeSince: when the run of free probes that Quiet counts began.
	FreeSince time.Time `json:"free_since,omitempty"`
	Reason    string    `json:"reason"` // why not free, or free
	FreeMB    int       `json:"free_mb"`
	Load      float64   `json:"load"`
	Task      string    `json:"task,omitempty"` // own running task
	// Unhealthy: consecutive probes of this cluster that found it unhealthy while nothing was on it; AutoResetAt: when
	// the queue last reset it by itself (auto_reset).
	Unhealthy   int       `json:"unhealthy,omitempty"`
	AutoResetAt time.Time `json:"auto_reset_at,omitempty"`
	// UnhealthyRun: the same run of unhealthy idle probes, but not zeroed when it starts an auto reset (Unhealthy is): a
	// watcher sees the count the decision was taken on (zoo_queue_cluster_unhealthy_run_probes). It ends (0) with the next
	// probe that finds the cluster healthy or not idle, e.g. under the reset's zoo lock.
	UnhealthyRun int `json:"unhealthy_run,omitempty"`
	// UnhealthyRunLast: the length of the last run that ended, kept until another one ends. Probes can come seconds
	// apart (fast_poll_seconds), so a run and its end can both fall between two scrapes (2026-12-13: a scrape every 30 s
	// saw one unhealthy probe, then the reset).
	UnhealthyRunLast int `json:"unhealthy_run_last,omitempty"`
	// Details: the last answered probe's details (Config.ProbeDetails); nil when off or not known.
	Details *ProbeDetails `json:"details,omitempty"`
	// State: the class of the last probe's verdict (Judge: free, busy, hold, blocked, unhealthy, guard; or unreachable).
	// ProbeOK: when a probe last got an answer; ProbeSec: how long the last probe took; LoadOK: it reported a load.
	State    string    `json:"state,omitempty"`
	ProbeOK  time.Time `json:"probe_ok,omitempty"`
	ProbeSec float64   `json:"probe_s,omitempty"`
	LoadOK   bool      `json:"load_ok,omitempty"`
	// Reset: a reset of this cluster was started and its end has not been seen yet (reset.go resetProgress).
	Reset *ResetTrack `json:"reset,omitempty"`
}

// ProbeDetails: see Config.ProbeDetails. Leases / FinishedPods -1 = not reported.
type ProbeDetails struct {
	APIOK        bool `json:"api_ok"`
	Leases       int  `json:"leases"`
	FinishedPods int  `json:"finished_pods"`
}

// ResetTrack: when a reset was started and what started it (auto | cancel | manual).
type ResetTrack struct {
	At      time.Time `json:"at"`
	Trigger string    `json:"trigger"`
}

func NewState() *State {
	return &State{Jobs: map[string]*JobState{}, Pins: map[string]string{}, Machines: map[string]*MachineState{}}
}

func LoadState(dir string) (*State, error) {
	b, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if os.IsNotExist(err) {
		return NewState(), nil
	}
	if err != nil {
		return nil, err
	}
	s := NewState()
	if err := json.Unmarshal(b, s); err != nil {
		return nil, fmt.Errorf("state.json: %w", err)
	}
	return s, nil
}

// Save writes atomically (temp file + rename).
func (s *State) Save(dir string) error {
	s.Updated = time.Now()
	b, err := json.MarshalIndent(s, "", " ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp := filepath.Join(dir, "state.json.tmp")
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, "state.json"))
}

// Sync adds the jobs of the file that the state does not know, refreshes the mutable fields (priority, window, disabled,
// depends_on) of known ones, and applies refusals. Tasks are only created once: a started job is not re-planned.
func (s *State) Sync(cfg *Config, jobs []Job, ledger *Ledger, scen func(set string) ([]ScItem, error)) {
	for i, j := range jobs {
		js := s.Jobs[j.ID]
		if js == nil {
			js = &JobState{Job: j, Seq: i}
			s.Jobs[j.ID] = js
		} else {
			js.Job.Priority, js.Job.Window, js.Job.Disabled, js.Job.DependsOn = j.Priority, j.Window, j.Disabled, j.DependsOn
			js.Job.Lanes = j.Lanes // read when a batch is launched: a running batch keeps its lanes, the next one uses the new value
			if !js.started() {     // where a job may run can still change before its first batch (e.g. a field added by a newer build)
				js.Job.Machines, js.Job.Clusters = j.Machines, j.Clusters
			}
		}
		js.Refuse = ""
		if err := cfg.CheckJob(js.Job, ledger); err != nil {
			js.Refuse = err.Error()
			continue
		}
		if len(js.Tasks) > 0 {
			continue
		}
		items, err := scen(js.Job.Set)
		if err != nil {
			js.Refuse = err.Error()
			continue
		}
		if js.Job.ShardsAuto {
			js.Job.Shards = cfg.autoShards(js.Job) // fixed when the job is planned (a job is planned once)
		}
		js.Tasks = PlanTasks(js.Job, items)
		if len(js.Tasks) == 0 || len(js.Tasks[0].Order) == 0 {
			js.Tasks = nil
			js.Refuse = "no scenarios"
		}
	}
}

// started: some task of the job has begun (a batch was launched).
func (js *JobState) started() bool {
	for _, t := range js.Tasks {
		if t.Attempt > 0 {
			return true
		}
	}
	return false
}

// PlanTasks: repeat x shards tasks; each holds its deterministic share of scenarios.
func PlanTasks(j Job, items []ScItem) []*Task {
	var ts []*Task
	for r := 1; r <= j.Repeat; r++ {
		for sh := 0; sh < j.Shards; sh++ {
			ids := ShardIDs(items, j.IDs, j.Shards, sh)
			if len(ids) == 0 {
				continue
			}
			t := &Task{ID: fmt.Sprintf("%s#%d#%d", j.ID, r, sh), Job: j.ID, Repeat: r, Shard: sh, Status: TaskPending,
				Order: ids, Scenarios: map[string]*ScState{}}
			for _, id := range ids {
				t.Scenarios[id] = &ScState{Status: ScPending}
			}
			ts = append(ts, t)
		}
	}
	return ts
}

// Terminal: the task will not run again.
func (t *Task) Terminal() bool { return t.Status == TaskDone || t.Status == TaskIncomplete }

// Todo: scenarios that still need a valid run (pending, or invalid with reruns left).
func (t *Task) Todo() []string {
	var ids []string
	for _, id := range t.Order {
		if st := t.Scenarios[id].Status; st == ScPending || st == ScInvalid {
			ids = append(ids, id)
		}
	}
	return ids
}

// JobDone: every task of the job is terminal.
func (js *JobState) JobDone() bool {
	if len(js.Tasks) == 0 {
		return false
	}
	for _, t := range js.Tasks {
		if !t.Terminal() {
			return false
		}
	}
	return true
}

// JobStatus is the derived status of a job for status output.
func (s *State) JobStatus(id string) string {
	js := s.Jobs[id]
	switch {
	case js == nil:
		return "unknown"
	case js.Refuse != "":
		return "refused"
	case js.Cancel:
		return "cancelled"
	case js.Job.Disabled:
		return "disabled"
	case js.JobDone():
		for _, t := range js.Tasks {
			if t.Status == TaskIncomplete {
				return "done-with-invalid"
			}
		}
		return "done"
	}
	run, doneN := 0, 0
	for _, t := range js.Tasks {
		if t.Status == TaskRunning {
			run++
		}
		if t.Terminal() {
			doneN++
		}
	}
	if run > 0 {
		return "running"
	}
	for _, d := range js.Job.DependsOn {
		if dj := s.Jobs[d]; dj == nil || !dj.JobDone() {
			return "blocked"
		}
	}
	if doneN > 0 {
		return "partial"
	}
	return "pending"
}

// AttemptResult is what one scenario of one batch came out as, read from the machine.
type AttemptResult struct {
	Present   bool // the scenario is in a results.json
	Unrun     bool // the batch was stopped before it (no attempt used)
	Invalid   string
	Outage    int  // lines of 429 / 5xx / connection / timeout / retry in its logs (model arms)
	Hold      bool // the hold file appeared while its chunk ran (GPU / contention flag)
	Started   time.Time
	DurSec    float64
	TokensIn  int
	TokensOut int
	Calls     int
	Model     string
}

// InvalidReason: why the result is not scored (empty = valid). Same flags as the matrix driver's check: the runner's
// own invalid, a model outage, plus contention (the hold file appeared) and a scenario that never reported.
func (r AttemptResult) InvalidReason(modelArm bool) string {
	switch {
	case !r.Present:
		return "no result"
	case r.Invalid != "":
		return "runner: " + r.Invalid
	case modelArm && r.Outage > 0:
		return fmt.Sprintf("model outage (%d lines)", r.Outage)
	case r.Hold:
		return "hold file appeared during the run (contention)"
	}
	return ""
}

// Reconcile folds the outcome of one batch into the task: valid results are recorded, invalid ones are kept for a
// rerun on the same machine while reruns are left (maxReruns), then become final_invalid. Scenarios the batch never
// reached (stop) use no attempt. It returns the scenarios to rerun (ids still pending or invalid).
func (t *Task) Reconcile(res map[string]AttemptResult, modelArm bool, maxReruns int, win Window) []string {
	return t.reconcile(res, nil, modelArm, maxReruns, win)
}

// reconcile is Reconcile with the batch's seen results (nil = none: a batch that runs each id once).
func (t *Task) reconcile(res map[string]AttemptResult, seen map[string]time.Time, modelArm bool, maxReruns int, win Window) []string {
	for _, id := range t.Cur {
		t.fold(id, res[id], seen, modelArm, maxReruns, win)
	}
	t.Cur = nil
	return t.settle()
}

// stale: the result is one already folded from this batch (seen).
func stale(seen map[string]time.Time, id string, r AttemptResult) bool {
	at, ok := seen[id]
	return ok && r.Present && r.Started.Equal(at)
}

// fold records one scenario's attempt; seen (may be nil) is the batch's record of folded results.
func (t *Task) fold(id string, r AttemptResult, seen map[string]time.Time, modelArm bool, maxReruns int, win Window) {
	sc := t.Scenarios[id]
	if sc == nil || r.Unrun {
		return
	}
	if stale(seen, id, r) {
		r = AttemptResult{Outage: r.Outage} // the later run never reported
	} else if r.Present && seen != nil {
		seen[id] = r.Started
	}
	sc.Attempts++
	sc.WallAll += r.DurSec
	why := r.InvalidReason(modelArm)
	if why != "" {
		sc.WastedIn += r.TokensIn
		sc.WastedOut += r.TokensOut
		sc.Reasons = append(sc.Reasons, why)
		if sc.Attempts > maxReruns {
			sc.Status = ScFinalInvalid
		} else {
			sc.Status = ScInvalid
		}
		return
	}
	sc.Status = ScOK
	sc.TokensIn, sc.TokensOut, sc.Calls = r.TokensIn, r.TokensOut, r.Calls
	sc.WallSec, sc.Started, sc.Model, sc.Machine = r.DurSec, r.Started, r.Model, t.Machine
	end := r.Started.Add(time.Duration(r.DurSec * float64(time.Second)))
	sc.NightSec = win.Overlap(r.Started, end).Seconds()
	sc.Window = win.Class(r.Started, end)
}

// settle ends the task's run: done / incomplete when nothing is left, else pending; it returns what is left.
func (t *Task) settle() []string {
	todo := t.Todo()
	if len(todo) == 0 {
		t.Status = TaskDone
		for _, sc := range t.Scenarios {
			if sc.Status == ScFinalInvalid {
				t.Status = TaskIncomplete
			}
		}
		t.Ended = time.Now()
	} else {
		t.Status = TaskPending // caller decides whether to go on right away (rerun on the same cluster) or to wait
	}
	return todo
}

// Ledger is the one-shot record of blind sets: a blind set is run by one job, once.
type Ledger struct {
	Entries []LedgerEntry `json:"entries"`
	path    string
}

type LedgerEntry struct {
	Set string    `json:"set"`
	Job string    `json:"job"`
	At  time.Time `json:"at"`
}

func LoadLedger(dir string) (*Ledger, error) {
	l := &Ledger{path: filepath.Join(dir, "exam-ledger.json")}
	b, err := os.ReadFile(l.path)
	if os.IsNotExist(err) {
		return l, nil
	}
	if err != nil {
		return nil, err
	}
	return l, json.Unmarshal(b, l)
}

func (l *Ledger) Find(set string) *LedgerEntry {
	for i := range l.Entries {
		if l.Entries[i].Set == set {
			return &l.Entries[i]
		}
	}
	return nil
}

// Claim records that job j starts blind set `set`. A second job on the same set is refused; the same job (more tasks,
// a restart) is fine. The ledger is written before anything runs.
func (l *Ledger) Claim(set, job string, at time.Time) error {
	if e := l.Find(set); e != nil {
		if e.Job == job {
			return nil
		}
		return fmt.Errorf("blind set %s already run by job %s", set, e.Job)
	}
	l.Entries = append(l.Entries, LedgerEntry{set, job, at})
	sort.Slice(l.Entries, func(i, j int) bool { return l.Entries[i].At.Before(l.Entries[j].At) })
	b, err := json.MarshalIndent(l, "", " ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(l.path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(l.path, b, 0o644)
}
