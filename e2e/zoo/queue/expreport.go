package main

// The report of an experiment: per arm what was measured, and the verdict against the criteria that were written
// down with the experiment (ExpJudge). It reads what the controller archived (state/results/<task>/aN/c*/results.json
// and <scenario>/clean.json) and the task times of the state: no log is parsed.
//
// Measures:
//   detect_s        results.json: seconds from the start of the injection to the detection (per scenario)
//   task_total_s    the task: controller started -> finished
//   first_injection_s  the first injection of the batch, seconds after the task started (dispatch, preparation, the
//                   first reset or its skip)
//   opening_reset_s the reset before a scenario: the sum of its phases; a skipped reset counts 0 (the check takes a few seconds)

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type scenRun struct {
	Arm, Task, Scn string
	Detected       bool
	DetectS        float64
	Outcome        string
	Invalid        bool
	OpeningS       float64
	HasOpening     bool
}

type batchRun struct {
	Arm       string
	TotalS    float64
	FirstInjS float64
	HasFirst  bool
}

type armResultsFile struct {
	Results []struct {
		ID       string    `json:"id"`
		Detected bool      `json:"detected"`
		DetectS  float64   `json:"detect_s"`
		Outcome  string    `json:"outcome"`
		Invalid  string    `json:"invalid"`
		Started  time.Time `json:"started"`
	} `json:"results"`
}

type cleanRecord struct {
	Skipped bool `json:"skipped"`
	Phases  []struct {
		Sec float64 `json:"sec"`
	} `json:"phases"`
}

// collectExperiment reads every finished task of the experiment. open = tasks not finished yet.
func collectExperiment(stateDir string, st *State, e *Experiment) (runs []scenRun, batches []batchRun, open int) {
	for _, js := range st.Jobs {
		if js.Job.Exp == nil || js.Job.Exp.ID != e.ID {
			continue
		}
		arm := js.Job.Exp.Arm
		for _, t := range js.Tasks {
			if t.Status != TaskDone && t.Status != TaskIncomplete {
				open++
				continue
			}
			dir := filepath.Join(stateDir, "results", batchSafe.ReplaceAllString(t.ID, "_"), fmt.Sprintf("a%d", t.Attempt))
			b := batchRun{Arm: arm}
			if !t.Started.IsZero() && !t.Ended.IsZero() {
				b.TotalS = t.Ended.Sub(t.Started).Seconds()
			}
			first := time.Time{}
			files, _ := filepath.Glob(filepath.Join(dir, "c*", "results.json"))
			sort.Strings(files)
			for _, f := range files {
				raw, err := os.ReadFile(f)
				if err != nil {
					continue
				}
				var rf armResultsFile
				if json.Unmarshal(raw, &rf) != nil {
					continue
				}
				for _, r := range rf.Results {
					sr := scenRun{Arm: arm, Task: t.ID, Scn: r.ID, Detected: r.Detected, DetectS: r.DetectS, Outcome: r.Outcome, Invalid: r.Invalid != ""}
					sr.OpeningS, sr.HasOpening = openingReset(filepath.Join(filepath.Dir(f), r.ID, "clean.json"))
					runs = append(runs, sr)
					if !r.Started.IsZero() && (first.IsZero() || r.Started.Before(first)) {
						first = r.Started
					}
				}
			}
			if !first.IsZero() && !t.Started.IsZero() {
				b.FirstInjS, b.HasFirst = first.Sub(t.Started).Seconds(), true
			}
			batches = append(batches, b)
		}
	}
	return runs, batches, open
}

// openingReset: the reset at the start of a scenario, from its clean.json. The records are the attempts; the first one
// is the reset (or the skip) the scenario started from.
func openingReset(path string) (float64, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	var rs []cleanRecord
	if json.Unmarshal(raw, &rs) != nil || len(rs) == 0 {
		return 0, false
	}
	if rs[0].Skipped {
		return 0, true
	}
	sum := 0.0
	for _, p := range rs[0].Phases {
		sum += p.Sec
	}
	return sum, len(rs[0].Phases) > 0
}

func median(v []float64) float64 {
	if len(v) == 0 {
		return math.NaN()
	}
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	if len(s)%2 == 1 {
		return s[len(s)/2]
	}
	return (s[len(s)/2-1] + s[len(s)/2]) / 2
}

func mean(v []float64) float64 {
	if len(v) == 0 {
		return math.NaN()
	}
	t := 0.0
	for _, x := range v {
		t += x
	}
	return t / float64(len(v))
}

// ExpCheck: one criterion and how it came out.
type ExpCheck struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

type ArmReport struct {
	Arm        string              `json:"arm"`
	Batches    int                 `json:"batches"`
	Runs       int                 `json:"runs"`
	Detected   int                 `json:"detected"`
	Invalid    int                 `json:"invalid"`
	Means      map[string]float64  `json:"means"`
	DetectMed  map[string]float64  `json:"detect_s_median_by_scenario"`
	Outcomes   map[string][]string `json:"outcomes_by_scenario"`
	DetectedBy map[string]string   `json:"detected_by_scenario"`
}

type ExpReport struct {
	ID      string      `json:"id"`
	Arms    []ArmReport `json:"arms"`
	Open    int         `json:"open_tasks"`
	Checks  []ExpCheck  `json:"checks"`
	Verdict string      `json:"verdict"` // pass | fail | insufficient | no judge
}

// BuildExpReport computes the per-arm numbers and the verdict.
func BuildExpReport(e *Experiment, runs []scenRun, batches []batchRun, open int) ExpReport {
	rep := ExpReport{ID: e.ID, Open: open}
	byArm := map[string]*ArmReport{}
	for _, a := range e.Arms {
		ar := &ArmReport{Arm: a.Name, Means: map[string]float64{}, DetectMed: map[string]float64{}, Outcomes: map[string][]string{}, DetectedBy: map[string]string{}}
		byArm[a.Name] = ar
		var tot, first, open_ []float64
		for _, b := range batches {
			if b.Arm == a.Name {
				ar.Batches++
				tot = append(tot, b.TotalS)
				if b.HasFirst {
					first = append(first, b.FirstInjS)
				}
			}
		}
		det := map[string][]float64{}
		cnt, dcnt := map[string]int{}, map[string]int{}
		outs := map[string]map[string]bool{}
		for _, r := range runs {
			if r.Arm != a.Name {
				continue
			}
			ar.Runs++
			cnt[r.Scn]++
			if r.Invalid {
				ar.Invalid++
			}
			if r.Detected {
				ar.Detected++
				dcnt[r.Scn]++
				det[r.Scn] = append(det[r.Scn], r.DetectS)
			}
			if outs[r.Scn] == nil {
				outs[r.Scn] = map[string]bool{}
			}
			outs[r.Scn][r.Outcome] = true
			if r.HasOpening {
				open_ = append(open_, r.OpeningS)
			}
		}
		for s, v := range det {
			ar.DetectMed[s] = median(v)
		}
		for s, n := range cnt {
			ar.DetectedBy[s] = fmt.Sprintf("%d/%d", dcnt[s], n)
			for o := range outs[s] {
				ar.Outcomes[s] = append(ar.Outcomes[s], o)
			}
			sort.Strings(ar.Outcomes[s])
		}
		ar.Means["task_total_s"], ar.Means["first_injection_s"], ar.Means["opening_reset_s"] = mean(tot), mean(first), mean(open_)
		rep.Arms = append(rep.Arms, *ar)
	}
	j := e.Judge
	if j.Control == "" && !j.NoInvalid {
		rep.Verdict = "no judge"
		return rep
	}
	need := j.MinBatches
	if need <= 0 {
		need = e.reps()
		if e.Batch != "set" {
			need = e.reps() * len(e.IDs)
		}
	}
	for _, a := range rep.Arms {
		if a.Batches < need {
			rep.Verdict = "insufficient"
			rep.Checks = append(rep.Checks, ExpCheck{Name: "enough batches", OK: false, Detail: fmt.Sprintf("arm %s: %d finished of %d needed", a.Arm, a.Batches, need)})
		}
	}
	if rep.Verdict == "insufficient" {
		return rep
	}
	ctl := byArm[j.Control]
	if j.NoInvalid {
		n := 0
		for _, a := range rep.Arms {
			n += a.Invalid
		}
		rep.Checks = append(rep.Checks, ExpCheck{Name: "no invalid run", OK: n == 0, Detail: fmt.Sprintf("%d invalid", n)})
	}
	if ctl != nil {
		for _, a := range rep.Arms {
			if a.Arm == j.Control {
				continue
			}
			scns := map[string]bool{}
			for s := range ctl.DetectedBy {
				scns[s] = true
			}
			for s := range a.DetectedBy {
				scns[s] = true
			}
			names := make([]string, 0, len(scns))
			for s := range scns {
				names = append(names, s)
			}
			sort.Strings(names)
			for _, s := range names {
				if j.SameDetection {
					rep.Checks = append(rep.Checks, ExpCheck{Name: fmt.Sprintf("%s vs %s: detection of %s", a.Arm, j.Control, s),
						OK: share(a.DetectedBy[s]) == share(ctl.DetectedBy[s]), Detail: a.DetectedBy[s] + " vs " + ctl.DetectedBy[s]})
				}
				if j.SameOutcome {
					rep.Checks = append(rep.Checks, ExpCheck{Name: fmt.Sprintf("%s vs %s: outcome of %s", a.Arm, j.Control, s),
						OK: strings.Join(a.Outcomes[s], ",") == strings.Join(ctl.Outcomes[s], ","), Detail: strings.Join(a.Outcomes[s], ",") + " vs " + strings.Join(ctl.Outcomes[s], ",")})
				}
				if j.DetectDiffS > 0 {
					ma, mc := a.DetectMed[s], ctl.DetectMed[s]
					if !math.IsNaN(ma) && !math.IsNaN(mc) && ma+mc != 0 {
						rep.Checks = append(rep.Checks, ExpCheck{Name: fmt.Sprintf("%s vs %s: detect_s of %s", a.Arm, j.Control, s),
							OK: math.Abs(ma-mc) <= j.DetectDiffS, Detail: fmt.Sprintf("median %.0f vs %.0f s (limit %.0f)", ma, mc, j.DetectDiffS)})
					}
				}
			}
			for _, g := range j.MinGain {
				ga, gc := a.Means[g.Metric], ctl.Means[g.Metric]
				ok := !math.IsNaN(ga) && !math.IsNaN(gc) && gc-ga >= g.Seconds
				rep.Checks = append(rep.Checks, ExpCheck{Name: fmt.Sprintf("%s vs %s: %s gain", a.Arm, j.Control, g.Metric), OK: ok,
					Detail: fmt.Sprintf("%.0f vs %.0f s, gain %.0f (needed %.0f)", ga, gc, gc-ga, g.Seconds)})
			}
		}
	}
	rep.Verdict = "pass"
	for _, c := range rep.Checks {
		if !c.OK {
			rep.Verdict = "fail"
		}
	}
	return rep
}

func share(s string) string { return s }

// Text: the report as plain text.
func (r ExpReport) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "experiment %s: %s", r.ID, r.Verdict)
	if r.Open > 0 {
		fmt.Fprintf(&b, " (%d task(s) not finished)", r.Open)
	}
	b.WriteString("\n")
	for _, a := range r.Arms {
		fmt.Fprintf(&b, "  arm %-10s batches %d  runs %d  detected %d  invalid %d  task_total %s  first_injection %s  opening_reset %s\n",
			a.Arm, a.Batches, a.Runs, a.Detected, a.Invalid, sec(a.Means["task_total_s"]), sec(a.Means["first_injection_s"]), sec(a.Means["opening_reset_s"]))
		scns := make([]string, 0, len(a.DetectedBy))
		for s := range a.DetectedBy {
			scns = append(scns, s)
		}
		sort.Strings(scns)
		for _, s := range scns {
			fmt.Fprintf(&b, "      %-34s detected %s  detect_s median %s  outcome %s\n", s, a.DetectedBy[s], sec(a.DetectMed[s]), strings.Join(a.Outcomes[s], ","))
		}
	}
	for _, c := range r.Checks {
		mark := "ok  "
		if !c.OK {
			mark = "FAIL"
		}
		fmt.Fprintf(&b, "  [%s] %s: %s\n", mark, c.Name, c.Detail)
	}
	return b.String()
}

func sec(v float64) string {
	if math.IsNaN(v) {
		return "-"
	}
	return fmt.Sprintf("%.0fs", v)
}
