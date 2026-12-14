package main

// Metrics: what the controller sees, for Prometheus (2026-12-13: most of the trouble of a day of queue runs was outside
// the clusters: a machine or its WSL that could not be reached, a port forward that died, slow or failed resets, the
// auto reset after three unhealthy probes, a running task whose batch could not be read (STALE), one slow machine that
// made a whole probe round take twenty minutes). Off unless `metrics: host:port` is set; GET /metrics only, the text
// exposition format, standard library only.
//
// The engine goroutine owns the state. After every tick it builds a Snapshot (plain values, no pointer into the state)
// and hands it over under a mutex; a scrape renders the latest snapshot. Values that depend on the time of the scrape
// (the running tick's age, whether a running task is stale) are computed then.
//
// Labels are the config's machine label and cluster name, job and task ids, and fixed words (state, trigger, result,
// code, kind). Nothing from the probe's free text, no ssh target, no path, no key name, no model url.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Cluster states of zoo_queue_cluster_state, in output order. free..unreachable are the probe's classes (judge);
// quiet = free but not yet quiet long enough to be taken; running / stale = a task of this controller is on it (stale:
// its batch has not been read for a while, as `status` marks it); resetting = a reset was started and has not ended;
// unknown = not probed since the controller started or since its batch ended.
var clusterStates = []string{StFree, "quiet", "running", "stale", StBusy, StHold, StBlocked, StUnhealthy, StGuard, StUnreachable, "resetting", "unknown"}

var (
	tickBuckets  = []float64{1, 5, 15, 30, 60, 120, 300, 600, 1200, 1800, 3600}
	resetBuckets = []float64{30, 60, 120, 180, 300, 600, 900, 1200, 1800, 3600}
)

type histogram struct {
	Bounds []float64
	Counts []uint64 // per bound, not cumulative
	Sum    float64
	N      uint64
}

func newHistogram(b []float64) *histogram {
	return &histogram{Bounds: b, Counts: make([]uint64, len(b))}
}

func (h *histogram) observe(v float64) {
	for i, b := range h.Bounds {
		if v <= b {
			h.Counts[i]++
			break
		}
	}
	h.Sum += v
	h.N++
}

func (h *histogram) clone() *histogram {
	c := *h
	c.Counts = append([]uint64(nil), h.Counts...)
	return &c
}

// engineMetrics: what only this process knows (durations) and the hand-over to the HTTP side.
type engineMetrics struct {
	// engine goroutine only
	ticks    map[string]*histogram // kind (full | light)
	lastTick map[string]float64
	resets   map[[2]string]*histogram // machine, cluster

	mu        sync.Mutex
	snap      *Snapshot
	tickSince time.Time // start of the tick in progress, zero between ticks
}

func newEngineMetrics() *engineMetrics {
	return &engineMetrics{ticks: map[string]*histogram{}, lastTick: map[string]float64{}, resets: map[[2]string]*histogram{}}
}

func (m *engineMetrics) observeReset(machine, cluster string, sec float64) {
	k := [2]string{machine, cluster}
	if m.resets[k] == nil {
		m.resets[k] = newHistogram(resetBuckets)
	}
	m.resets[k].observe(sec)
}

// tickStart marks the start of a tick (seen live by a scrape during the tick) and returns it.
func (e *Engine) tickStart() time.Time {
	t := e.now()
	e.met.mu.Lock()
	e.met.tickSince = time.Now()
	e.met.mu.Unlock()
	return t
}

// tickDone records the tick's duration and publishes a new snapshot.
func (e *Engine) tickDone(kind string, start time.Time) {
	d := e.now().Sub(start).Seconds()
	if e.met.ticks[kind] == nil {
		e.met.ticks[kind] = newHistogram(tickBuckets)
	}
	e.met.ticks[kind].observe(d)
	e.met.lastTick[kind] = d
	e.met.mu.Lock()
	e.met.tickSince = time.Time{}
	e.met.mu.Unlock()
	e.publish()
}

// publish hands the current state over to the metrics endpoint.
func (e *Engine) publish() {
	s := e.snapshot()
	e.met.mu.Lock()
	e.met.snap = s
	e.met.mu.Unlock()
}

// Snapshot is everything a scrape renders. It shares nothing with the state.
// Metric-only values of zoo_queue_tasks{status}: pending tasks the engine never takes.
const (
	TaskCancelled = "cancelled" // pending task of a cancelled job
	TaskDisabled  = "disabled"  // pending task of a disabled job
)

type Snapshot struct {
	Updated    time.Time
	StaleAfter time.Duration
	Clusters   []ClusterSnap
	Machines   []MachineSnap
	Tasks      []TaskSnap // running
	Jobs       []JobSnap
	TaskStatus map[string]int
	Unfetched  int // batch archives not copied back yet (archive.go)
	Resets     []ResetCount
	Batches    []BatchCount
	Reasons    []ReasonCount
	Ticks      map[string]*histogram
	LastTick   map[string]float64
	ResetDur   map[[2]string]*histogram
}

type ClusterSnap struct {
	Machine, Cluster string
	State            string // one of clusterStates; "running" turns into "stale" when Polled is old at the scrape
	Free             bool
	Probed, ProbeOK  time.Time
	ProbeSec         float64
	Unhealthy        int
	UnhealthyRun     int
	UnhealthyRunLast int
	AutoResetAt      time.Time
	Details          *ProbeDetails
	Polled           time.Time // of the running task
}

// ReasonCount: invalid-attempt reasons kept in the state for one cluster, by class (reasonClass).
type ReasonCount struct {
	Machine, Cluster, Class string
	N                       int
}

// reasonClass: a reason is the runner's or the controller's free text; only its class is exported. integrity = the reset could not bring the cluster back to its recorded baseline (cluster integrity);
// unclean = the reset did not end clean for another reason (alerts not quiet, a volume); inject = the fault did not go
// in or had no effect; no_result = the attempt left no result (interrupted, cancelled, lock, vanished batch).
func reasonClass(r string) string {
	switch {
	case strings.Contains(r, "cluster integrity"):
		return "integrity"
	case strings.Contains(r, "unclean"):
		return "unclean"
	case strings.Contains(r, "inject"):
		return "inject"
	case strings.HasPrefix(r, "no result"):
		return "no_result"
	}
	return "other"
}

type MachineSnap struct {
	Machine string
	ProbeOK time.Time // the probe the values come from; zero = none
	FreeMB  int
	Load    float64
	LoadOK  bool
}

type TaskSnap struct {
	Job, Task, Machine, Cluster string
	Polled                      time.Time
}

type JobSnap struct {
	Job                       string
	Valid, Invalid, Remaining int
}

func (e *Engine) snapshot() *Snapshot {
	st := e.st
	s := &Snapshot{Updated: st.Updated, StaleAfter: staleLimit(e.cfg), TaskStatus: map[string]int{},
		Ticks: map[string]*histogram{}, LastTick: map[string]float64{}, ResetDur: map[[2]string]*histogram{}, Unfetched: len(st.Unfetched)}
	for i := range e.cfg.Machines {
		m := &e.cfg.Machines[i]
		ms0 := MachineSnap{Machine: m.Label}
		for j := range m.Clusters {
			cl := &m.Clusters[j]
			ms := st.Machines[clusterKey(m.Label, cl.Name)]
			cs := ClusterSnap{Machine: m.Label, Cluster: cl.Name, State: "unknown"}
			own := e.ownTask(m.Label, cl.Name)
			if ms != nil {
				cs.Free, cs.Probed, cs.ProbeOK, cs.ProbeSec, cs.Unhealthy = ms.Free && own == nil, ms.At, ms.ProbeOK, ms.ProbeSec, ms.Unhealthy
				cs.UnhealthyRun, cs.UnhealthyRunLast, cs.AutoResetAt = ms.UnhealthyRun, ms.UnhealthyRunLast, ms.AutoResetAt
				if ms.Details != nil {
					d := *ms.Details
					cs.Details = &d
				}
				switch {
				case own != nil:
				case ms.Reset != nil:
					cs.State = "resetting"
				case ms.State == StFree && !e.quietEnough(ms):
					cs.State = "quiet"
				case ms.State != "":
					cs.State = ms.State
				}
				if !ms.ProbeOK.IsZero() && ms.ProbeOK.After(ms0.ProbeOK) {
					ms0.ProbeOK, ms0.FreeMB, ms0.Load, ms0.LoadOK = ms.ProbeOK, ms.FreeMB, ms.Load, ms.LoadOK
				}
			}
			if own != nil {
				cs.State, cs.Polled = "running", own.Polled
			}
			s.Clusters = append(s.Clusters, cs)
		}
		s.Machines = append(s.Machines, ms0)
	}
	reasons := map[[3]string]int{}
	for _, id := range sortedJobIDs(st) {
		js := st.Jobs[id]
		j := JobSnap{Job: id}
		for _, t := range js.Tasks {
			for _, sc := range t.Scenarios {
				for _, r := range sc.Reasons {
					if t.Machine == "" {
						break
					}
					reasons[[3]string{t.Machine, t.Cluster, reasonClass(r)}]++
				}
			}
			// A task the engine will never take (cancelled or disabled job) is not
			// pending work; running / done / incomplete keep their meaning.
			switch {
			case t.Status == TaskPending && js.Cancel:
				s.TaskStatus[TaskCancelled]++
			case t.Status == TaskPending && js.Job.Disabled:
				s.TaskStatus[TaskDisabled]++
			default:
				s.TaskStatus[t.Status]++
			}
			j.Valid += countStatus(t, ScOK)
			j.Invalid += countStatus(t, ScFinalInvalid)
			if !t.Terminal() {
				j.Remaining += len(t.Todo())
			}
			if t.Status == TaskRunning {
				s.Tasks = append(s.Tasks, TaskSnap{Job: id, Task: t.ID, Machine: t.Machine, Cluster: t.Cluster, Polled: t.Polled})
			}
		}
		s.Jobs = append(s.Jobs, j)
	}
	for k, n := range reasons {
		s.Reasons = append(s.Reasons, ReasonCount{Machine: k[0], Cluster: k[1], Class: k[2], N: n})
	}
	sort.Slice(s.Reasons, func(i, j int) bool {
		a, b := s.Reasons[i], s.Reasons[j]
		return a.Machine+"\x00"+a.Cluster+"\x00"+a.Class < b.Machine+"\x00"+b.Cluster+"\x00"+b.Class
	})
	if c := st.Counts; c != nil {
		s.Resets = append([]ResetCount(nil), c.Resets...)
		s.Batches = append([]BatchCount(nil), c.Batches...)
	}
	for k, h := range e.met.ticks {
		s.Ticks[k] = h.clone()
	}
	for k, v := range e.met.lastTick {
		s.LastTick[k] = v
	}
	for k, h := range e.met.resets {
		s.ResetDur[k] = h.clone()
	}
	return s
}

// exitCode: a batch's rc as a label value (digits, else "other").
func exitCode(rc string) string {
	if _, err := strconv.Atoi(rc); err != nil {
		return "other"
	}
	return rc
}

// promWriter writes the text exposition format: one HELP / TYPE header per family, then its samples.
type promWriter struct {
	w *bufio.Writer
}

func (p promWriter) family(name, typ, help string) {
	fmt.Fprintf(p.w, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, typ)
}

// sample writes name{labels} value; labels are name, value pairs.
func (p promWriter) sample(name string, v float64, labels ...string) {
	var b strings.Builder
	b.WriteString(name)
	if len(labels) > 0 {
		b.WriteByte('{')
		for i := 0; i+1 < len(labels); i += 2 {
			if i > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, "%s=\"%s\"", labels[i], escLabel(labels[i+1]))
		}
		b.WriteByte('}')
	}
	fmt.Fprintf(p.w, "%s %s\n", b.String(), fmtFloat(v)) // a write error sticks in the bufio.Writer: Flush returns it
}

func (p promWriter) histogram(name string, h *histogram, labels ...string) {
	var cum uint64
	for i, b := range h.Bounds {
		cum += h.Counts[i]
		p.sample(name+"_bucket", float64(cum), append(append([]string(nil), labels...), "le", fmtFloat(b))...)
	}
	p.sample(name+"_bucket", float64(h.N), append(append([]string(nil), labels...), "le", "+Inf")...)
	p.sample(name+"_sum", h.Sum, labels...)
	p.sample(name+"_count", float64(h.N), labels...)
}

var labelEsc = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

func escLabel(s string) string { return labelEsc.Replace(s) }

func fmtFloat(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

func unix(t time.Time) float64 { return float64(t.UnixMilli()) / 1000 }

func b01(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// RenderMetrics writes the snapshot in the Prometheus text format. now: the time of the scrape; tickSince: start of the
// tick in progress (zero = none).
func RenderMetrics(w io.Writer, s *Snapshot, now, tickSince time.Time) error {
	bw := bufio.NewWriter(w)
	p := promWriter{bw}
	p.family("zoo_queue_up", "gauge", "1 while the controller serves metrics.")
	p.sample("zoo_queue_up", 1)
	if s == nil {
		return bw.Flush()
	}
	if !s.Updated.IsZero() {
		p.family("zoo_queue_state_updated_timestamp_seconds", "gauge", "When the controller last saved its state (end of a tick).")
		p.sample("zoo_queue_state_updated_timestamp_seconds", unix(s.Updated))
	}
	p.family("zoo_queue_tick_running_seconds", "gauge", "How long the tick in progress has been running; 0 between ticks.")
	run := 0.0
	if !tickSince.IsZero() {
		run = now.Sub(tickSince).Seconds()
	}
	p.sample("zoo_queue_tick_running_seconds", run)
	kinds := sortedKeys(s.LastTick)
	if len(kinds) > 0 {
		p.family("zoo_queue_tick_last_duration_seconds", "gauge", "Duration of the last tick (full: jobs, running batches, probe of every idle cluster, dispatch; light: running batches only).")
		for _, k := range kinds {
			p.sample("zoo_queue_tick_last_duration_seconds", s.LastTick[k], "kind", k)
		}
		p.family("zoo_queue_tick_duration_seconds", "histogram", "Duration of the ticks since the controller started.")
		for _, k := range kinds {
			p.histogram("zoo_queue_tick_duration_seconds", s.Ticks[k], "kind", k)
		}
	}

	p.family("zoo_queue_cluster_state", "gauge", "The cluster's state as the controller sees it: 1 for the current state, 0 for the others.")
	for _, c := range s.Clusters {
		st := c.State
		if st == "running" && !c.Polled.IsZero() && now.Sub(c.Polled) > s.StaleAfter {
			st = "stale"
		}
		for _, v := range clusterStates {
			p.sample("zoo_queue_cluster_state", b01(v == st), "machine", c.Machine, "cluster", c.Cluster, "state", v)
		}
	}
	p.family("zoo_queue_cluster_free", "gauge", "1 when the last probe found the cluster free to take (no task of this controller on it).")
	for _, c := range s.Clusters {
		p.sample("zoo_queue_cluster_free", b01(c.Free), "machine", c.Machine, "cluster", c.Cluster)
	}
	p.family("zoo_queue_cluster_unhealthy_probes", "gauge", "Consecutive probes that found the idle cluster unhealthy (auto_reset counts these).")
	for _, c := range s.Clusters {
		p.sample("zoo_queue_cluster_unhealthy_probes", float64(c.Unhealthy), "machine", c.Machine, "cluster", c.Cluster)
	}
	p.family("zoo_queue_cluster_unhealthy_run_probes", "gauge", "The run of unhealthy idle probes; unlike zoo_queue_cluster_unhealthy_probes not zeroed when it starts an auto reset (the count the decision was taken on).")
	for _, c := range s.Clusters {
		p.sample("zoo_queue_cluster_unhealthy_run_probes", float64(c.UnhealthyRun), "machine", c.Machine, "cluster", c.Cluster)
	}
	p.family("zoo_queue_cluster_unhealthy_run_last_probes", "gauge", "Length of the last run of unhealthy idle probes that ended (healthy, not idle, or under the reset's lock), kept until another run ends: probes seconds apart can start and end a run between two scrapes.")
	for _, c := range s.Clusters {
		p.sample("zoo_queue_cluster_unhealthy_run_last_probes", float64(c.UnhealthyRunLast), "machine", c.Machine, "cluster", c.Cluster)
	}
	p.family("zoo_queue_cluster_auto_reset_timestamp_seconds", "gauge", "When the controller last started an auto reset of the cluster (auto_reset); absent = never.")
	for _, c := range s.Clusters {
		if !c.AutoResetAt.IsZero() {
			p.sample("zoo_queue_cluster_auto_reset_timestamp_seconds", unix(c.AutoResetAt), "machine", c.Machine, "cluster", c.Cluster)
		}
	}
	p.family("zoo_queue_cluster_api_ok", "gauge", "probe_details: 1 when the cluster API answered on its machine at the last answered probe, 0 when not.")
	for _, c := range s.Clusters {
		if c.Details != nil {
			p.sample("zoo_queue_cluster_api_ok", b01(c.Details.APIOK), "machine", c.Machine, "cluster", c.Cluster)
		}
	}
	p.family("zoo_queue_cluster_cleanup_leases", "gauge", "probe_details: scenario cleanup leases still pending in the cluster's work dir (residue the next reset sweeps).")
	for _, c := range s.Clusters {
		if c.Details != nil && c.Details.Leases >= 0 {
			p.sample("zoo_queue_cluster_cleanup_leases", float64(c.Details.Leases), "machine", c.Machine, "cluster", c.Cluster)
		}
	}
	p.family("zoo_queue_cluster_finished_pods", "gauge", "probe_details: pods in the cluster that finished (not Running or Pending) and are still there.")
	for _, c := range s.Clusters {
		if c.Details != nil && c.Details.FinishedPods >= 0 {
			p.sample("zoo_queue_cluster_finished_pods", float64(c.Details.FinishedPods), "machine", c.Machine, "cluster", c.Cluster)
		}
	}
	p.family("zoo_queue_cluster_probe_timestamp_seconds", "gauge", "When the cluster was last probed (answered or not). Clusters with a running task are not probed.")
	for _, c := range s.Clusters {
		if !c.Probed.IsZero() {
			p.sample("zoo_queue_cluster_probe_timestamp_seconds", unix(c.Probed), "machine", c.Machine, "cluster", c.Cluster)
		}
	}
	p.family("zoo_queue_cluster_probe_success_timestamp_seconds", "gauge", "When a probe of the cluster last got an answer from its machine.")
	for _, c := range s.Clusters {
		if !c.ProbeOK.IsZero() {
			p.sample("zoo_queue_cluster_probe_success_timestamp_seconds", unix(c.ProbeOK), "machine", c.Machine, "cluster", c.Cluster)
		}
	}
	p.family("zoo_queue_cluster_probe_duration_seconds", "gauge", "Time the last probe round spent on the cluster (probe, heal, auto reset start).")
	for _, c := range s.Clusters {
		if !c.Probed.IsZero() {
			p.sample("zoo_queue_cluster_probe_duration_seconds", c.ProbeSec, "machine", c.Machine, "cluster", c.Cluster)
		}
	}

	p.family("zoo_queue_machine_probe_timestamp_seconds", "gauge", "Time of the probe the machine's memory and load come from.")
	for _, m := range s.Machines {
		if !m.ProbeOK.IsZero() {
			p.sample("zoo_queue_machine_probe_timestamp_seconds", unix(m.ProbeOK), "machine", m.Machine)
		}
	}
	p.family("zoo_queue_machine_free_memory_bytes", "gauge", "Free (available) memory the probe reported.")
	for _, m := range s.Machines {
		if !m.ProbeOK.IsZero() && m.FreeMB > 0 {
			p.sample("zoo_queue_machine_free_memory_bytes", float64(m.FreeMB)*1024*1024, "machine", m.Machine)
		}
	}
	p.family("zoo_queue_machine_load", "gauge", "The load average the probe reported (1 minute on Linux, 5 minutes on macOS).")
	for _, m := range s.Machines {
		if !m.ProbeOK.IsZero() && m.LoadOK {
			p.sample("zoo_queue_machine_load", m.Load, "machine", m.Machine)
		}
	}

	p.family("zoo_queue_resets_total", "counter", "Resets of a cluster by trigger (auto, cancel, manual) and result (success, failure). Kept in state.json.")
	rs := append([]ResetCount(nil), s.Resets...)
	sort.Slice(rs, func(i, j int) bool {
		a, b := rs[i], rs[j]
		return a.Machine+"\x00"+a.Cluster+"\x00"+a.Trigger+"\x00"+a.Result < b.Machine+"\x00"+b.Cluster+"\x00"+b.Trigger+"\x00"+b.Result
	})
	for _, r := range rs {
		p.sample("zoo_queue_resets_total", float64(r.N), "machine", r.Machine, "cluster", r.Cluster, "trigger", r.Trigger, "result", r.Result)
	}
	if len(s.ResetDur) > 0 {
		p.family("zoo_queue_reset_duration_seconds", "histogram", "Duration of the resets whose end the controller saw since it started (start to the first idle probe).")
		keys := make([][2]string, 0, len(s.ResetDur))
		for k := range s.ResetDur {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool { return keys[i][0]+"\x00"+keys[i][1] < keys[j][0]+"\x00"+keys[j][1] })
		for _, k := range keys {
			p.histogram("zoo_queue_reset_duration_seconds", s.ResetDur[k], "machine", k[0], "cluster", k[1])
		}
	}

	p.family("zoo_queue_batches_total", "counter", "Batches of this controller that ended, by exit code (137 = the batch process vanished). Kept in state.json.")
	bs := append([]BatchCount(nil), s.Batches...)
	sort.Slice(bs, func(i, j int) bool {
		a, b := bs[i], bs[j]
		return a.Machine+"\x00"+a.Cluster+"\x00"+a.Code < b.Machine+"\x00"+b.Cluster+"\x00"+b.Code
	})
	for _, b := range bs {
		p.sample("zoo_queue_batches_total", float64(b.N), "machine", b.Machine, "cluster", b.Cluster, "code", b.Code)
	}
	p.family("zoo_queue_invalid_reasons", "gauge", "Reasons of invalid attempts kept in the state, by cluster and class (integrity, unclean, inject, no_result, other). Falls when jobs are removed.")
	for _, r := range s.Reasons {
		p.sample("zoo_queue_invalid_reasons", float64(r.N), "machine", r.Machine, "cluster", r.Cluster, "class", r.Class)
	}
	p.family("zoo_queue_task_polled_timestamp_seconds", "gauge", "When the controller last read the batch of a running task.")
	for _, t := range s.Tasks {
		if !t.Polled.IsZero() {
			p.sample("zoo_queue_task_polled_timestamp_seconds", unix(t.Polled), "job", t.Job, "task", t.Task, "machine", t.Machine, "cluster", t.Cluster)
		}
	}
	p.family("zoo_queue_task_stale", "gauge", "1 when a running task's batch has not been read for three poll intervals (at least 3 minutes): `status` shows it STALE.")
	for _, t := range s.Tasks {
		p.sample("zoo_queue_task_stale", b01(!t.Polled.IsZero() && now.Sub(t.Polled) > s.StaleAfter), "job", t.Job, "task", t.Task, "machine", t.Machine, "cluster", t.Cluster)
	}
	p.family("zoo_queue_stale_after_seconds", "gauge", "A running task whose batch was not read for this long is stale.")
	p.sample("zoo_queue_stale_after_seconds", s.StaleAfter.Seconds())
	p.family("zoo_queue_results_unfetched", "gauge", "Batch results that could not be copied back to the controller yet (it keeps trying).")
	p.sample("zoo_queue_results_unfetched", float64(s.Unfetched))
	p.family("zoo_queue_tasks", "gauge", "Tasks by status: pending (real work the engine will take), running, done, incomplete; cancelled / disabled = still-pending tasks of cancelled / disabled jobs (never taken; cancel wins).")
	for _, k := range []string{TaskPending, TaskRunning, TaskDone, TaskIncomplete, TaskCancelled, TaskDisabled} {
		p.sample("zoo_queue_tasks", float64(s.TaskStatus[k]), "status", k)
	}
	p.family("zoo_queue_job_scenarios", "gauge", "Scenario runs of a job: valid, invalid (final, no rerun left), remaining (still to run).")
	for _, j := range s.Jobs {
		p.sample("zoo_queue_job_scenarios", float64(j.Valid), "job", j.Job, "status", "valid")
		p.sample("zoo_queue_job_scenarios", float64(j.Invalid), "job", j.Job, "status", "invalid")
		p.sample("zoo_queue_job_scenarios", float64(j.Remaining), "job", j.Job, "status", "remaining")
	}
	return bw.Flush()
}

// ServeHTTP: GET (or HEAD) /metrics.
func (m *engineMetrics) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/metrics" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	m.mu.Lock()
	s, since := m.snap, m.tickSince
	m.mu.Unlock()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_ = RenderMetrics(w, s, time.Now(), since)
}

// serveMetrics listens on addr and serves m in the background; addr "" = off (nothing listens, stop is nil).
func serveMetrics(addr string, m *engineMetrics) (stop func(), err error) {
	if addr == "" {
		return nil, nil
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	srv := &http.Server{Handler: m, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Printf("%s metrics server: %v\n", time.Now().Format("2006-01-02 15:04:05"), err)
		}
	}()
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}, nil
}
