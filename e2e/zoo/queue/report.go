package main

import (
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"text/tabwriter"
	"time"
)

const defaultScenarioSec = 900 // ETA fallback before any scenario finished

// meanWall: average wall seconds of valid scenarios (of one job if it has any, else of all).
func meanWall(st *State, job string) float64 {
	avg := func(only string) float64 {
		var s float64
		var n int
		for id, js := range st.Jobs {
			if only != "" && id != only {
				continue
			}
			for _, t := range js.Tasks {
				for _, sc := range t.Scenarios {
					if sc.Status == ScOK && sc.WallSec > 0 {
						s += sc.WallSec
						n++
					}
				}
			}
		}
		if n == 0 {
			return 0
		}
		return s / float64(n)
	}
	if v := avg(job); v > 0 {
		return v
	}
	if v := avg(""); v > 0 {
		return v
	}
	return defaultScenarioSec
}

// jobRemaining: scenario runs still to do for a job, and the time that takes on one cluster with the task's lanes.
func jobRemaining(st *State, js *JobState, lanes int) (n int, sec float64) {
	for _, t := range js.Tasks {
		if !t.Terminal() {
			n += len(t.Todo())
		}
	}
	return n, float64(n) * meanWall(st, js.Job.ID) / float64(max(lanes, 1))
}

// WriteStatus: what runs where, the queue, an ETA. cfg may be nil-safe for machine lists.
func WriteStatus(w io.Writer, cfg *Config, st *State, ctlAlive bool, now time.Time) {
	win, _ := ParseWindow(cfg.Night.Start, cfg.Night.End, cfg.Night.TZ)
	nw := "day"
	if win.Contains(now) {
		nw = "night"
	}
	fmt.Fprintf(w, "controller: %s    state updated %s    now: %s window (night %s-%s %s)\n\n", map[bool]string{true: "running", false: "NOT running"}[ctlAlive],
		st.Updated.Local().Format("01-02 15:04:05"), nw, cfg.Night.Start, cfg.Night.End, cfg.Night.TZ)
	stale := 0
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "CLUSTER\tSTATE\tTASK\tDETAIL")
	for _, m := range cfg.Machines {
		for _, cl := range m.Clusters {
			key := clusterKey(m.Label, cl.Name)
			ms := st.Machines[key]
			if ms == nil {
				fmt.Fprintf(tw, "%s\t-\t\tnot probed yet\n", key)
				continue
			}
			state, task := "free", ""
			switch {
			case ms.Task != "":
				state, task = "running", ms.Task
				if t := findTask(st, ms.Task); t != nil {
					task = fmt.Sprintf("%s (%d/%d ok, attempt %d)", t.ID, countStatus(t, ScOK), len(t.Order), t.Attempt)
					if age := staleAge(cfg, t, now); age > 0 {
						// the numbers are what the controller last read, not what is true now: say so in the row itself
						state = "running?"
						task += fmt.Sprintf(" STALE: last read %s (%s ago), the machine may be unreachable; progress unknown", t.Polled.Local().Format("15:04:05"), fmtDur(age.Seconds()))
						stale++
					}
				}
			case !ms.Free:
				state = "not free"
			case ms.Quiet < cfg.QuietProbes:
				state = fmt.Sprintf("quiet %d/%d", ms.Quiet, cfg.QuietProbes)
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s (probe %s, free %d MB, load %.1f)\n", key, state, task, ms.Reason, ms.At.Local().Format("15:04:05"), ms.FreeMB, ms.Load)
		}
	}
	tw.Flush()
	if n := len(st.Unfetched); n > 0 {
		fmt.Fprintf(w, "\n!! %d batch result(s) not copied back yet (the controller keeps trying; do not score these jobs before they are):\n", n)
		for _, u := range st.Unfetched {
			fmt.Fprintf(w, "   %s attempt %d on %s/%s, since %s, %d tries: %s\n", u.Task, u.Attempt, u.Machine, u.Cluster, u.Since.Local().Format("01-02 15:04"), u.Tries, u.Err)
		}
	}
	if stale > 0 {
		fmt.Fprintf(w, "\n!! %d running task(s) are STALE: the controller has not been able to read their batch for a while. Their progress (n/m ok) and the job rows below may be out of date; the batches themselves may have finished or died. Check the machine before saying anything about them.\n", stale)
	}
	fmt.Fprintln(w)
	tw = tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "JOB\tSTATUS\tPRIO\tWINDOW\tARM\tTASKS\tVALID/TOTAL\tTO DO\tETA\tNOTE")
	var totalSec float64
	for _, id := range sortedJobIDs(st) {
		js := st.Jobs[id]
		valid, total, tdone := 0, 0, 0
		for _, t := range js.Tasks {
			total += len(t.Order)
			valid += countStatus(t, ScOK)
			if t.Terminal() {
				tdone++
			}
		}
		n, sec := jobRemaining(st, js, js.Job.Lanes)
		eta := "-"
		if n > 0 && js.Refuse == "" && !js.Job.Disabled {
			eta = fmtDur(sec)
			totalSec += sec
		}
		note := js.Refuse
		if note == "" && js.Job.Window == "night" && n > 0 {
			note = "starts only in the night window"
		}
		fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%s\t%d/%d\t%d/%d\t%d\t%s\t%s\n", id, st.JobStatus(id), js.Job.Priority, js.Job.Window, js.Job.Arm.Label(),
			tdone, len(js.Tasks), valid, total, n, eta, note)
	}
	tw.Flush()
	slots := 0
	for _, m := range cfg.Machines {
		slots += len(m.Clusters)
	}
	if totalSec > 0 {
		fmt.Fprintf(w, "\nrough ETA of the whole queue: %s of work / up to %d clusters (no pricing; mean wall time of finished scenarios, %d s before any)\n", fmtDur(totalSec), slots, defaultScenarioSec)
	}
}

func findTask(st *State, id string) *Task {
	for _, js := range st.Jobs {
		for _, t := range js.Tasks {
			if t.ID == id {
				return t
			}
		}
	}
	return nil
}

func sortedJobIDs(st *State) []string {
	ids := make([]string, 0, len(st.Jobs))
	for id := range st.Jobs {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(a, b int) bool {
		ja, jb := st.Jobs[ids[a]], st.Jobs[ids[b]]
		if ja.Job.Priority != jb.Job.Priority {
			return ja.Job.Priority < jb.Job.Priority
		}
		return ja.Seq < jb.Seq
	})
	return ids
}

func fmtDur(sec float64) string {
	d := time.Duration(sec * float64(time.Second)).Round(time.Minute)
	return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
}

// Totals is a sum over scenarios.
type Totals struct {
	Scenarios int     `json:"scenarios"` // valid
	Invalid   int     `json:"final_invalid"`
	Reruns    int     `json:"reruns"` // attempts beyond the first
	Calls     int     `json:"calls"`
	TokensIn  int     `json:"tokens_in"`
	TokensOut int     `json:"tokens_out"`
	WastedIn  int     `json:"wasted_tokens_in"` // spent on runs that were not scored
	WastedOut int     `json:"wasted_tokens_out"`
	WallSec   float64 `json:"wall_s"`
}

func (t *Totals) add(sc *ScState) {
	switch sc.Status {
	case ScOK:
		t.Scenarios++
		t.Calls += sc.Calls
		t.TokensIn += sc.TokensIn
		t.TokensOut += sc.TokensOut
		t.WallSec += sc.WallSec
	case ScFinalInvalid:
		t.Invalid++
	}
	if sc.Attempts > 1 {
		t.Reruns += sc.Attempts - 1
	}
	t.WastedIn += sc.WastedIn
	t.WastedOut += sc.WastedOut
}

// Report: totals per job, per model (arm) and per window class (night / day / mixed: where the scenario's run fell).
type Report struct {
	Jobs     map[string]*Totals `json:"jobs"`
	Models   map[string]*Totals `json:"models"`
	Windows  map[string]*Totals `json:"windows"`
	Machines map[string]*Totals `json:"machines"`
}

func BuildReport(st *State) Report {
	r := Report{map[string]*Totals{}, map[string]*Totals{}, map[string]*Totals{}, map[string]*Totals{}}
	get := func(m map[string]*Totals, k string) *Totals {
		if m[k] == nil {
			m[k] = &Totals{}
		}
		return m[k]
	}
	for id, js := range st.Jobs {
		for _, t := range js.Tasks {
			for _, sc := range t.Scenarios {
				if sc.Attempts == 0 {
					continue
				}
				get(r.Jobs, id).add(sc)
				get(r.Models, js.Job.Arm.Label()).add(sc)
				w := sc.Window
				if w == "" {
					w = "n/a (no valid run)"
				}
				get(r.Windows, w).add(sc)
				if sc.Machine != "" {
					get(r.Machines, sc.Machine).add(sc)
				}
			}
		}
	}
	return r
}

func (r Report) Write(w io.Writer) {
	for _, sec := range []struct {
		name string
		m    map[string]*Totals
	}{{"JOB", r.Jobs}, {"MODEL", r.Models}, {"WINDOW", r.Windows}, {"MACHINE", r.Machines}} {
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		fmt.Fprintf(tw, "%s\tVALID\tFINAL-INVALID\tRERUNS\tCALLS\tTOKENS IN\tTOKENS OUT\tWASTED IN/OUT\tWALL\n", sec.name)
		keys := make([]string, 0, len(sec.m))
		for k := range sec.m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			t := sec.m[k]
			fmt.Fprintf(tw, "%s\t%d\t%d\t%d\t%d\t%d\t%d\t%d/%d\t%s\n", k, t.Scenarios, t.Invalid, t.Reruns, t.Calls, t.TokensIn, t.TokensOut, t.WastedIn, t.WastedOut, fmtDur(t.WallSec))
		}
		tw.Flush()
		fmt.Fprintln(w)
	}
	fmt.Fprintln(w, "window = where the scenario's valid run fell: night (all of it inside the night window), day, mixed. Tokens are the API usage the runner recorded; no prices.")
}

func (r Report) JSON(w io.Writer) error {
	b, err := json.MarshalIndent(r, "", " ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(w, strings.TrimSpace(string(b)))
	return err
}

// staleAge: how long a running task has not been read (0 = fresh, or never recorded). A task is stale after three full
// poll intervals (at least three minutes) without a successful read of its batch.
func staleAge(cfg *Config, t *Task, now time.Time) time.Duration {
	if t.Polled.IsZero() || t.Status != TaskRunning {
		return 0
	}
	if age := now.Sub(t.Polled); age > staleLimit(cfg) {
		return age
	}
	return 0
}

// staleLimit: three full poll intervals, at least three minutes.
func staleLimit(cfg *Config) time.Duration {
	return max(3*time.Duration(max(cfg.PollSeconds, 1))*time.Second, 3*time.Minute)
}
