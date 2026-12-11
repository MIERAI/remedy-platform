package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func twoArms() Experiment {
	return Experiment{ID: "ab", Set: "v5", IDs: []string{"s1", "s2", "s3"}, Reps: 2, Ref: "abc123", Arm: Arm{None: true},
		Env:  map[string]string{"ZOO_X": "base", "ZOO_Y": "keep"},
		Arms: []ExpArm{{Name: "off", Env: map[string]string{"ZOO_X": "off"}}, {Name: "on", Ref: "def456", Env: map[string]string{"ZOO_X": "on"}}}}
}

func TestExpandCountsIdsAndInterleave(t *testing.T) {
	e := twoArms()
	jobs, err := e.Expand()
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 3*2*2 {
		t.Fatalf("jobs %d, want 12 (3 scenarios x 2 arms x 2 repeats)", len(jobs))
	}
	seen := map[string]bool{}
	firstOn := 0
	for i, j := range jobs {
		if seen[j.ID] {
			t.Errorf("duplicate id %s", j.ID)
		}
		seen[j.ID] = true
		if j.Exp == nil || j.Exp.ID != "ab" || j.Unit != j.ID || j.Repeat != 1 || j.Shards != 1 || len(j.IDs) != 1 || !j.Arm.None {
			t.Errorf("job %s: %+v", j.ID, j)
		}
		if i%2 == 0 && j.Exp.Arm == "on" {
			firstOn++
		}
	}
	if firstOn != 3 { // 6 pairs, the arms alternate: half of them start with "on"
		t.Errorf("the arm that goes first must alternate: on first in %d of 6 pairs", firstOn)
	}
	again, _ := e.Expand()
	for i := range jobs {
		if jobs[i].ID != again[i].ID {
			t.Fatal("the expansion must be deterministic")
		}
	}
	// no interleave: the first arm always goes first
	f := false
	e.Interleave = &f
	flat, _ := e.Expand()
	for i := 0; i < len(flat); i += 2 {
		if flat[i].Exp.Arm != "off" {
			t.Fatalf("without interleave the first arm goes first: %s", flat[i].ID)
		}
	}
}

func TestExpandEnvRefPinsAndReruns(t *testing.T) {
	e := twoArms()
	zero := 0
	e.MaxReruns = &zero
	e.Machines = []string{"m1"}
	e.Arms[1].Clusters = []string{"m1/c1"}
	e.Lanes = 1
	jobs, _ := e.Expand()
	for _, j := range jobs {
		switch j.Exp.Arm {
		case "off":
			if j.Ref != "abc123" || j.Env["ZOO_X"] != "off" || j.Env["ZOO_Y"] != "keep" || len(j.Clusters) != 0 {
				t.Errorf("off: %+v", j)
			}
		case "on":
			if j.Ref != "def456" || j.Env["ZOO_X"] != "on" || j.Env["ZOO_Y"] != "keep" || len(j.Clusters) != 1 {
				t.Errorf("on: %+v", j)
			}
		}
		if j.MaxReruns != -1 || len(j.Machines) != 1 || j.Lanes != 1 {
			t.Errorf("%s: reruns %d machines %v lanes %d", j.ID, j.MaxReruns, j.Machines, j.Lanes)
		}
	}
}

func TestExpandBatchSet(t *testing.T) {
	e := twoArms()
	e.Batch = "set"
	jobs, _ := e.Expand()
	if len(jobs) != 2*2 {
		t.Fatalf("jobs %d, want 4", len(jobs))
	}
	if len(jobs[0].IDs) != 3 || jobs[0].Exp.Scn != "" {
		t.Errorf("a set batch holds every scenario: %+v", jobs[0])
	}
}

func TestExperimentValidation(t *testing.T) {
	bad := map[string]func(e *Experiment){
		"id":            func(e *Experiment) { e.ID = "Bad Id" },
		"ids":           func(e *Experiment) { e.IDs = nil },
		"two arms":      func(e *Experiment) { e.Arms = e.Arms[:1] },
		"duplicate arm": func(e *Experiment) { e.Arms[1].Name = "off" },
		"no ref":        func(e *Experiment) { e.Ref = ""; e.Arms[0].Ref = "" },
		"control":       func(e *Experiment) { e.Judge.Control = "nope" },
		"metric": func(e *Experiment) {
			e.Judge = ExpJudge{Control: "off", MinGain: []Gain{{Metric: "speed", Seconds: 1}}}
		},
		"judge no control": func(e *Experiment) { e.Judge = ExpJudge{SameOutcome: true} },
		"batch":            func(e *Experiment) { e.Batch = "all" },
	}
	for name, mut := range bad {
		e := twoArms()
		mut(&e)
		if _, err := e.Expand(); err == nil {
			t.Errorf("%s must be refused", name)
		}
	}
	e := twoArms()
	if err := e.Validate(); err != nil {
		t.Errorf("good experiment refused: %v", err)
	}
}

func TestLoadJobsExpandsExperiments(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "jobs.yaml")
	y := `jobs:
 - {id: plain, set: main, arm: none}
experiments:
 - id: ab
   set: v5
   ids: [s1, s2]
   arm: none
   ref: abc
   reps: 1
   arms: [{name: off}, {name: on, env: {ZOO_RESET_SKIP: "on"}}]
   judge: {control: off, same_outcome: true}
`
	must(t, os.WriteFile(p, []byte(y), 0o644))
	jobs, err := LoadJobs(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1+4 || jobs[0].ID != "plain" {
		t.Fatalf("jobs %d", len(jobs))
	}
	exps, err := LoadExperiments(p)
	if err != nil || len(exps) != 1 || exps[0].Judge.Control != "off" {
		t.Fatalf("experiments %+v %v", exps, err)
	}
	// a job id that an experiment also makes is refused
	must(t, os.WriteFile(p, []byte(y+" \n"), 0o644))
	y2 := strings.Replace(y, "jobs:\n - {id: plain, set: main, arm: none}", "jobs:\n - {id: ab-r1-s1-off, set: main, arm: none}", 1)
	must(t, os.WriteFile(p, []byte(y2), 0o644))
	if _, err := LoadJobs(p); err == nil {
		t.Error("a duplicate job id must be refused")
	}
}

// ---- the report

type fixtureRun struct {
	arm      string
	scn      string
	detected bool
	detectS  float64
	outcome  string
	invalid  string
	skipped  bool
	phases   float64
	totalS   float64
	firstS   float64
}

// writeExpFixture lays out a state and an archive for the given runs: one single-scenario batch each.
func writeExpFixture(t *testing.T, e *Experiment, runs []fixtureRun) (string, *State) {
	t.Helper()
	dir := t.TempDir()
	st := NewState()
	base := time.Date(2026, 12, 11, 2, 0, 0, 0, time.UTC)
	for i, r := range runs {
		id := fmt.Sprintf("%s-r%d-%s-%s", e.ID, i, r.scn, r.arm)
		js := &JobState{Job: Job{ID: id, Exp: &JobExp{ID: e.ID, Arm: r.arm, Rep: i, Scn: r.scn}}}
		started := base.Add(time.Duration(i) * time.Hour)
		task := &Task{ID: id + "#1#0", Job: id, Status: TaskDone, Attempt: 1, Started: started, Ended: started.Add(time.Duration(r.totalS) * time.Second)}
		js.Tasks = []*Task{task}
		st.Jobs[id] = js
		ad := filepath.Join(dir, "results", batchSafe.ReplaceAllString(task.ID, "_"), "a1", "c001")
		must(t, os.MkdirAll(filepath.Join(ad, r.scn), 0o755))
		res := map[string]any{"results": []map[string]any{{"id": r.scn, "detected": r.detected, "detect_s": r.detectS, "outcome": r.outcome,
			"invalid": r.invalid, "started": started.Add(time.Duration(r.firstS) * time.Second)}}}
		b, _ := json.Marshal(res)
		must(t, os.WriteFile(filepath.Join(ad, "results.json"), b, 0o644))
		rec := map[string]any{"skipped": r.skipped}
		if !r.skipped {
			rec["phases"] = []map[string]any{{"name": "quiet", "sec": r.phases}}
		}
		cb, _ := json.Marshal([]any{rec})
		must(t, os.WriteFile(filepath.Join(ad, r.scn, "clean.json"), cb, 0o644))
	}
	return dir, st
}

func judged() Experiment {
	e := twoArms()
	e.IDs = []string{"s1"}
	e.Reps = 2
	e.Judge = ExpJudge{Control: "off", DetectDiffS: 20, SameDetection: true, SameOutcome: true, NoInvalid: true, MinGain: []Gain{{Metric: "first_injection_s", Seconds: 50}}}
	return e
}

func TestReportPassesWhenArmsAgreeAndTheGainIsThere(t *testing.T) {
	e := judged()
	runs := []fixtureRun{
		{arm: "off", scn: "s1", detected: true, detectS: 211, outcome: "report-only", phases: 80, totalS: 570, firstS: 85},
		{arm: "off", scn: "s1", detected: true, detectS: 212, outcome: "report-only", phases: 78, totalS: 575, firstS: 82},
		{arm: "on", scn: "s1", detected: true, detectS: 211, outcome: "report-only", skipped: true, totalS: 500, firstS: 6},
		{arm: "on", scn: "s1", detected: true, detectS: 215, outcome: "report-only", skipped: true, totalS: 505, firstS: 7},
	}
	dir, st := writeExpFixture(t, &e, runs)
	rs, bs, open := collectExperiment(dir, st, &e)
	if len(rs) != 4 || len(bs) != 4 || open != 0 {
		t.Fatalf("collected %d runs %d batches %d open", len(rs), len(bs), open)
	}
	rep := BuildExpReport(&e, rs, bs, open)
	if rep.Verdict != "pass" {
		t.Fatalf("verdict %s\n%s", rep.Verdict, rep.Text())
	}
	var on, off ArmReport
	for _, a := range rep.Arms {
		if a.Arm == "on" {
			on = a
		} else {
			off = a
		}
	}
	if off.Means["first_injection_s"] != 83.5 || on.Means["first_injection_s"] != 6.5 || on.Means["opening_reset_s"] != 0 || off.Means["opening_reset_s"] != 79 {
		t.Errorf("means: off %v on %v", off.Means, on.Means)
	}
	if !strings.Contains(rep.Text(), "experiment ab: pass") {
		t.Error(rep.Text())
	}
}

func TestReportFailsOnEachCriterion(t *testing.T) {
	ok := func(arm string) fixtureRun {
		return fixtureRun{arm: arm, scn: "s1", detected: true, detectS: 200, outcome: "report-only", phases: 80, totalS: 500, firstS: 80}
	}
	cases := map[string]func(on []*fixtureRun){
		"detection rate": func(on []*fixtureRun) { on[0].detected = false },
		"outcome":        func(on []*fixtureRun) { on[0].outcome = "resolved" },
		"detect_s":       func(on []*fixtureRun) { on[0].detectS, on[1].detectS = 260, 260 },
		"invalid":        func(on []*fixtureRun) { on[0].invalid = "unclean: x" },
		"gain":           func(on []*fixtureRun) {}, // both arms open at 80 s: no gain
	}
	for name, mut := range cases {
		e := judged()
		rs := []fixtureRun{ok("off"), ok("off"), ok("on"), ok("on")}
		mut([]*fixtureRun{&rs[2], &rs[3]})
		dir, st := writeExpFixture(t, &e, rs)
		runs, batches, open := collectExperiment(dir, st, &e)
		rep := BuildExpReport(&e, runs, batches, open)
		if rep.Verdict != "fail" {
			t.Errorf("%s: verdict %s, want fail\n%s", name, rep.Verdict, rep.Text())
		}
	}
}

func TestReportInsufficientUntilEveryArmHasItsBatches(t *testing.T) {
	e := judged()
	runs := []fixtureRun{
		{arm: "off", scn: "s1", detected: true, detectS: 200, outcome: "report-only", phases: 80, totalS: 500, firstS: 80},
		{arm: "on", scn: "s1", detected: true, detectS: 200, outcome: "report-only", skipped: true, totalS: 450, firstS: 5},
	}
	dir, st := writeExpFixture(t, &e, runs)
	rs, bs, open := collectExperiment(dir, st, &e)
	rep := BuildExpReport(&e, rs, bs, open)
	if rep.Verdict != "insufficient" {
		t.Errorf("verdict %s, want insufficient (2 repeats x 1 scenario needed per arm)\n%s", rep.Verdict, rep.Text())
	}
	// a task that is not finished counts as open
	for _, js := range st.Jobs {
		js.Tasks[0].Status = TaskRunning
	}
	_, _, open = collectExperiment(dir, st, &e)
	if open != 2 {
		t.Errorf("open %d", open)
	}
}

func TestReportWithoutAJudgeHasNoVerdict(t *testing.T) {
	e := twoArms()
	rep := BuildExpReport(&e, nil, nil, 0)
	if rep.Verdict != "no judge" {
		t.Errorf("verdict %s", rep.Verdict)
	}
}
