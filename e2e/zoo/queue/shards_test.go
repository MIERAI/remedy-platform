package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestShardsAutoAndExplicitNoRerun(t *testing.T) {
	cfg := testCfg(t)
	cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
	must(t, os.WriteFile(cfg.JobsFile, []byte(`jobs:
 - {id: a, set: main, arm: none, shards: auto, max_reruns: 0}
 - {id: b, set: main, arm: none, shards: auto, machines: [m1]}
 - {id: c, set: main, arm: none}
`), 0o644))
	jobs, err := LoadJobs(cfg.JobsFile)
	must(t, err)
	if !jobs[0].ShardsAuto || jobs[0].MaxReruns != -1 || jobs[2].MaxReruns != 2 || jobs[2].ShardsAuto {
		t.Fatalf("parsed: %+v / %+v", jobs[0], jobs[2])
	}
	// the jobs file round-trips (zoo-queue add rewrites it)
	out, err := yaml.Marshal(JobsFile{Jobs: jobs})
	must(t, err)
	if !strings.Contains(string(out), "shards: auto") || !strings.Contains(string(out), "max_reruns: 0") {
		t.Errorf("marshal lost auto / 0:\n%s", out)
	}
	var back JobsFile
	must(t, yaml.Unmarshal(out, &back))
	if !back.Jobs[0].ShardsAuto || back.Jobs[0].MaxReruns != -1 {
		t.Errorf("round trip: %+v", back.Jobs[0])
	}
	// auto = one shard per cluster the job may run on: testCfg has m1/c1 and m2/c1
	e := newEngine(t, cfg, &fakeTr{}, "2026-12-08 23:00")
	e.st.Sync(cfg, jobs, e.ledger, e.scen)
	if n := len(e.st.Jobs["a"].Tasks); n != 2 {
		t.Errorf("job a: %d tasks, want 2 (two clusters)", n)
	}
	if n := len(e.st.Jobs["b"].Tasks); n != 1 {
		t.Errorf("job b (machines [m1]): %d tasks, want 1", n)
	}
}

// a written max_reruns: 0 means the invalid scenario is not rerun
func TestNoRerunWhenZero(t *testing.T) {
	cfg := testCfg(t)
	cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
	must(t, os.WriteFile(cfg.JobsFile, []byte("jobs:\n - {id: j, set: main, arm: none, ids: [a1, a2], max_reruns: 0}\n"), 0o644))
	tr := &fakeTr{}
	e := newEngine(t, cfg, tr, "2026-12-08 23:00")
	_, _ = e.Tick(context.Background())
	tk := e.ownTask("m1", "c1")
	if tk == nil {
		t.Fatal("not started")
	}
	tr.collect = map[string]string{tk.Batch: collectOut} // a1 valid, a2 invalid
	n := len(tr.launched)
	_, _ = e.Tick(context.Background())
	if len(tr.launched) != n || tk.Status != TaskIncomplete {
		t.Errorf("rerun with max_reruns 0: launched %d->%d status %s", n, len(tr.launched), tk.Status)
	}
}

// an edited ref is reported once, and the job keeps its own
func TestRefEditWarned(t *testing.T) {
	cfg := testCfg(t)
	cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
	must(t, os.WriteFile(cfg.JobsFile, []byte("jobs:\n - {id: j, set: main, arm: none, ref: aaaaaaa1}\n"), 0o644))
	var logs []string
	e := newEngine(t, cfg, &fakeTr{}, "2026-12-08 23:00")
	e.logf = func(f string, a ...any) { logs = append(logs, f) }
	e.refOK["m1@aaaaaaa1"] = true
	_, _ = e.Tick(context.Background())
	must(t, os.WriteFile(cfg.JobsFile, []byte("jobs:\n - {id: j, set: main, arm: none, ref: bbbbbbb2}\n"), 0o644))
	_, _ = e.Tick(context.Background())
	_, _ = e.Tick(context.Background())
	warned := 0
	for _, l := range logs {
		if strings.Contains(l, "the job keeps") {
			warned++
		}
	}
	if warned != 1 || e.st.Jobs["j"].Job.Ref != "aaaaaaa1" {
		t.Errorf("warned %d times, ref %s", warned, e.st.Jobs["j"].Job.Ref)
	}
}

// shards >= scenarios: one scenario per task, none empty, none left out
func TestShardsOnePerTask(t *testing.T) {
	items := []ScItem{{"a1", "ca", false}, {"a2", "ca", false}, {"b1", "cb", false}, {"b2", "cb", false}, {"c1", "cc", true}}
	j := job("j", "main", func(j *Job) { j.Shards = 5 })
	ts := PlanTasks(j, items)
	if len(ts) != 5 {
		t.Fatalf("%d tasks, want 5", len(ts))
	}
	seen := map[string]bool{}
	for _, tk := range ts {
		if len(tk.Order) != 1 {
			t.Errorf("task %s has %v", tk.ID, tk.Order)
		}
		seen[tk.Order[0]] = true
	}
	if len(seen) != 5 {
		t.Errorf("scenarios covered: %v", seen)
	}
	j.Shards = 8 // more shards than scenarios: still 5 tasks
	if n := len(PlanTasks(j, items)); n != 5 {
		t.Errorf("shards 8: %d tasks, want 5", n)
	}
}
