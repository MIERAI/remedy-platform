package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// feedCollect is the collect output of a running (or ended) feed batch.
func feedCollect(alive bool, fed, taken, idle int, end bool, results ...string) string {
	st := "rc=\nalive=1\n"
	if !alive {
		st = "rc=0\nalive=0\n"
	}
	st += fmt.Sprintf("feed=1\nfed=%d\nidle=%d\nlanes=2\ntaken=%d\n", fed, idle, taken)
	if end {
		st += "feed_end=1\n"
	}
	out := "@@STATUS\n" + st + "@@META\ngitops=abc/1c\n@@CHUNKS\n@@OUTAGE\n@@UNRUN\n@@HOLDS\n@@RESULTS\n{\"results\":["
	var rs []string
	for _, r := range results {
		id, start, _ := strings.Cut(r, "@")
		rs = append(rs, fmt.Sprintf(`{"id":%q,"started":"2026-12-08T%s:00+09:00","duration_s":60}`, id, start))
	}
	return out + strings.Join(rs, ",") + "]}\n@@END\n"
}

// Lane-level pull: two tasks of one job (two repeats of the same shard) and another job, all for m1/c1. Task A's batch
// reports an idle lane: the next pending scenarios of the SAME job (task B's) are fed to it, B runs in A's batch, B's
// scenarios are folded as soon as results.json has them, B finishes while the batch lives, END is written when nothing
// of the job is left, and the other job's work is never fed.
func TestFeedIdleLanesWithTheSameJob(t *testing.T) {
	cfg := testCfg(t)
	cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
	must(t, os.WriteFile(cfg.JobsFile, []byte(`jobs:
 - {id: j, set: main, arm: none, ids: [a1, b1, b2], shards: 3, clusters: [m1/c1]}
 - {id: other, set: main, arm: none, ids: [a2], priority: 5, clusters: [m1/c1]}
`), 0o644))
	tr := &fakeTr{}
	e := newEngine(t, cfg, tr, "2026-12-08 23:00")
	ctx := context.Background()
	_, _ = e.Tick(ctx)
	a := e.ownTask("m1", "c1")
	if a == nil || a.ID != "j#1#0" || !reflect.DeepEqual(a.Cur, []string{"a1"}) {
		t.Fatalf("task A (a1) should run first: %+v", a)
	}
	b, c := e.st.Jobs["j"].Tasks[1], e.st.Jobs["j"].Tasks[2]
	other := e.st.Jobs["other"].Tasks[0]

	// 1. A runs a1 on lane 1, lane 2 idle: B's b1 is fed (one free lane: not C's b2, not the other job's a2)
	tr.collect = map[string]string{a.Batch: feedCollect(true, 0, 0, 1, false)}
	_, _ = e.Tick(ctx)
	if len(tr.feeds) != 1 || !strings.Contains(tr.feeds[0], "/queue/"+a.Batch+"/feed") {
		t.Fatalf("one feed script for A's batch: %q", tr.feeds)
	}
	if !strings.Contains(tr.feeds[0], "'b1'") || strings.Contains(tr.feeds[0], "'b2'") || strings.Contains(tr.feeds[0], "'a2'") {
		t.Errorf("only b1 of B is fed: %q", tr.feeds[0])
	}
	if b.Status != TaskRunning || b.Host != a.ID || b.Batch != a.Batch || b.Machine != "m1" || b.Cluster != "c1" || !reflect.DeepEqual(b.Cur, []string{"b1"}) {
		t.Fatalf("B runs in A's batch: %+v", b)
	}
	if !reflect.DeepEqual(a.Fed, []string{b.ID}) {
		t.Errorf("A records the fed task: %v", a.Fed)
	}

	// 2. the line is not taken yet: nothing more is fed
	tr.collect[a.Batch] = feedCollect(true, 1, 0, 1, false)
	_, _ = e.Tick(ctx)
	if len(tr.feeds) != 1 || c.Status != TaskPending {
		t.Fatalf("unconsumed line: no more feed (%d), C pending (%s)", len(tr.feeds), c.Status)
	}

	// 3. a1 done (B's b1 runs, one lane free): A's a1 is folded early, A stays running; C's b2 is fed
	tr.collect[a.Batch] = feedCollect(true, 1, 1, 1, false, "a1@23:01")
	_, _ = e.Tick(ctx)
	if a.Scenarios["a1"].Status != ScOK || len(a.Cur) != 0 || a.Status != TaskRunning {
		t.Fatalf("A: a1 folded early, still running: cur %v %+v %s", a.Cur, a.Scenarios["a1"], a.Status)
	}
	if len(tr.feeds) != 2 || !strings.Contains(tr.feeds[1], "'b2'") || c.Status != TaskRunning || c.Host != a.ID {
		t.Fatalf("C's b2 fed: %q %+v", tr.feeds, c)
	}

	// 4. b1 done while b2 runs: B is done while A's batch lives; no END while a lane still runs
	tr.collect[a.Batch] = feedCollect(true, 2, 2, 1, false, "a1@23:01", "b1@23:05")
	_, _ = e.Tick(ctx)
	if b.Status != TaskDone || b.Host != "" || b.Scenarios["b1"].Status != ScOK {
		t.Fatalf("B done while A's batch lives: %s %+v", b.Status, b.Scenarios["b1"])
	}
	if len(tr.feeds) != 2 {
		t.Fatalf("nothing to feed and a lane still runs: no END yet: %q", tr.feeds)
	}

	// 5. b2 done, both lanes idle, the job has nothing left: END
	tr.collect[a.Batch] = feedCollect(true, 2, 2, 2, false, "a1@23:01", "b1@23:05", "b2@23:07")
	_, _ = e.Tick(ctx)
	if c.Status != TaskDone || len(tr.feeds) != 3 || !strings.Contains(tr.feeds[2], "'END'") {
		t.Fatalf("C %s; END expected: %q", c.Status, tr.feeds)
	}
	if other.Status != TaskPending || other.Attempt != 0 {
		t.Errorf("another job is never fed: %+v", other)
	}

	// 6. END taken, the batch ends: A done, archived with B and C listed; the cluster is free and the other job starts
	tr.collect[a.Batch] = feedCollect(false, 3, 3, 2, true, "a1@23:01", "b1@23:05", "b2@23:07")
	_, _ = e.Tick(ctx)
	if a.Status != TaskDone {
		t.Fatalf("A %s", a.Status)
	}
	readme, _ := os.ReadFile(filepath.Join(cfg.StateDir, "results", "README.md"))
	if !strings.Contains(string(readme), b.ID) || !strings.Contains(string(readme), c.ID) {
		t.Errorf("archive line lists the fed tasks: %s", readme)
	}
	_, _ = e.Tick(ctx)
	if tk := e.ownTask("m1", "c1"); tk != other {
		t.Errorf("the other job takes the freed cluster: %+v", tk)
	}
}

// A batch of a lower-priority job ends (END) as soon as a lane is idle while a better job waits for the cluster, and a
// batch whose runner has no feed is left alone (folded only at its end, as before).
func TestFeedEndsForABetterJobAndIgnoresOldBatches(t *testing.T) {
	cfg := testCfg(t)
	cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
	must(t, os.WriteFile(cfg.JobsFile, []byte(`jobs:
 - {id: low, set: main, arm: none, ids: [a1, b1], repeat: 2, priority: 9, clusters: [m1/c1]}
`), 0o644))
	tr := &fakeTr{}
	e := newEngine(t, cfg, tr, "2026-12-08 23:00")
	ctx := context.Background()
	_, _ = e.Tick(ctx)
	a := e.ownTask("m1", "c1")
	// old runner: no feed section; a result already there is not folded before the batch ends, nothing is fed
	tr.collect = map[string]string{a.Batch: "@@STATUS\nrc=\nalive=1\n@@RESULTS\n{\"results\":[{\"id\":\"a1\",\"started\":\"2026-12-08T23:00:00+09:00\",\"duration_s\":60}]}\n@@END\n"}
	_, _ = e.Tick(ctx)
	if len(tr.feeds) != 0 || a.Scenarios["a1"].Status != ScPending {
		t.Fatalf("no-feed batch: feeds %q, a1 %s", tr.feeds, a.Scenarios["a1"].Status)
	}
	// a better job arrives; A's batch (now a feed batch) has an idle lane: END instead of B's scenarios
	must(t, os.WriteFile(cfg.JobsFile, []byte(`jobs:
 - {id: low, set: main, arm: none, ids: [a1, b1], repeat: 2, priority: 9, clusters: [m1/c1]}
 - {id: high, set: main, arm: none, ids: [a2], priority: 1, clusters: [m1/c1]}
`), 0o644))
	tr.collect[a.Batch] = feedCollect(true, 0, 0, 1, false, "a1@23:00")
	_, _ = e.Tick(ctx)
	if len(tr.feeds) != 1 || !strings.Contains(tr.feeds[0], "'END'") {
		t.Fatalf("END for the better job: %q", tr.feeds)
	}
	if b := e.st.Jobs["low"].Tasks[1]; b.Status != TaskPending {
		t.Errorf("B must not be fed: %+v", b)
	}
}

func TestParseCollectFeedAndHolds(t *testing.T) {
	out := "@@STATUS\nrc=\nalive=1\nfeed=1\nfed=3\nfeed_end=1\nidle=1\nlanes=2\ntaken=2\n@@HOLDS\non 1796738460\noff 1796738520\non 1796739000\n" +
		"@@RESULTS\n{\"results\":[{\"id\":\"x\",\"started\":\"2026-12-08T23:00:00+09:00\",\"duration_s\":60}," +
		"{\"id\":\"y\",\"started\":\"2026-12-08T23:05:00+09:00\",\"duration_s\":60}]}\n@@END\n"
	c, err := ParseCollect(out)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Feed || c.Fed != 3 || !c.FeedEnd || c.Idle != 1 || c.Lanes != 2 || c.Taken != 2 || c.Unconsumed() != 1 || len(c.Holds) != 2 {
		t.Fatalf("%+v", c)
	}
	// 1796738460 = 2026-12-08 23:01 JST: the hold overlaps x (23:00-23:01), not y (23:05-23:06, before the second on)
	r := c.AttemptResults([]string{"x", "y"})
	if !r["x"].Hold || r["y"].Hold {
		t.Errorf("hold per scenario: x %v y %v", r["x"].Hold, r["y"].Hold)
	}
}

// FeedScript and collect.sh on a real batch directory: lines appended as written, the feed state and the live outage
// count of a feed batch reach ParseCollect.
func TestFeedAndCollectScriptsOnDisk(t *testing.T) {
	w := t.TempDir()
	b := filepath.Join(w, "queue", "bt")
	must(t, os.MkdirAll(filepath.Join(b, "c001", "s1"), 0o755))
	must(t, os.WriteFile(filepath.Join(b, "env"), []byte("export ZQ_CHECK_OUTAGE='1'\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(b, "c001", "s1", "remedy.log"), []byte("ok\nHTTP Error 429: x\nretry 1/3 after 2s\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(b, "idle"), []byte("idle=1\nlanes=2\ntaken=0\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(b, "holds.txt"), []byte("on 1796738460\n"), 0o644))
	cl := &Cluster{WorkDir: w}
	run := func(sc string) string {
		cmd := exec.Command("bash", "-s")
		cmd.Stdin = strings.NewReader(script("common.sh") + sc)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return string(out)
	}
	// no feed file: the batch has no feed, nothing is written
	cmd := exec.Command("bash", "-s")
	cmd.Stdin = strings.NewReader(script("common.sh") + FeedScript(cl, "bt", []string{"s2"}))
	if err := cmd.Run(); err == nil {
		t.Error("feeding a batch without a feed file must fail")
	}
	must(t, os.WriteFile(filepath.Join(b, "feed"), nil, 0o644))
	if out := run(FeedScript(cl, "bt", []string{"s2", "it's"})); !strings.Contains(out, "fed") {
		t.Fatalf("feed: %q", out)
	}
	if got, _ := os.ReadFile(filepath.Join(b, "feed")); string(got) != "s2\nit's\n" {
		t.Errorf("feed file %q", got)
	}
	c, err := ParseCollect(run(CollectScript(cl, "bt")))
	if err != nil {
		t.Fatal(err)
	}
	if !c.Feed || c.Fed != 2 || c.FeedEnd || c.Idle != 1 || c.Lanes != 2 || c.Unconsumed() != 2 || c.Outage["s1"] != 2 || len(c.Holds) != 1 {
		t.Errorf("collect: %+v", c)
	}
	run(FeedScript(cl, "bt", []string{"END"}))
	if c, _ = ParseCollect(run(CollectScript(cl, "bt"))); !c.FeedEnd {
		t.Error("END not seen")
	}
}

// A repeat of an id that already ran in a batch is not fed into that batch (the runner keeps one result directory per
// id in a batch; the second run overwrote the first's): the batch ends and the repeat starts a batch of its own.
func TestFeedNeverRepeatsAnIDInOneBatch(t *testing.T) {
	cfg := testCfg(t)
	cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
	must(t, os.WriteFile(cfg.JobsFile, []byte(`jobs:
 - {id: j, set: main, arm: none, ids: [a1], repeat: 2, clusters: [m1/c1]}
`), 0o644))
	tr := &fakeTr{}
	e := newEngine(t, cfg, tr, "2026-12-08 23:00")
	ctx := context.Background()
	_, _ = e.Tick(ctx)
	a := e.ownTask("m1", "c1")
	if a == nil || a.ID != "j#1#0" {
		t.Fatalf("first repeat runs: %+v", a)
	}
	b := e.st.Jobs["j"].Tasks[1]
	firstBatch := a.Batch

	// a1 done, both lanes idle: B's a1 is not fed here; END ends the batch
	tr.collect = map[string]string{a.Batch: feedCollect(true, 0, 0, 2, false, "a1@23:00")}
	_, _ = e.Tick(ctx)
	if a.Scenarios["a1"].Status != ScOK {
		t.Fatalf("A's a1 folded: %+v", a.Scenarios["a1"])
	}
	if b.Status != TaskPending || b.Batch == firstBatch {
		t.Fatalf("B must not join A's batch: %+v", b)
	}
	if len(tr.feeds) != 1 || !strings.Contains(tr.feeds[0], "'END'") || strings.Contains(tr.feeds[0], "'a1'") {
		t.Fatalf("END, not a1, expected: %q", tr.feeds)
	}

	// the batch ends: B starts in a new batch (its own result directory)
	tr.collect[a.Batch] = feedCollect(false, 1, 1, 2, true, "a1@23:00")
	_, _ = e.Tick(ctx)
	_, _ = e.Tick(ctx)
	if a.Status != TaskDone || b.Status != TaskRunning || b.Batch == firstBatch || b.Host != "" {
		t.Fatalf("A %s; B %s in batch %q (first %q) host %q", a.Status, b.Status, b.Batch, firstBatch, b.Host)
	}
}

// Exclusive scenarios hold every lane of a batch: nothing is fed beside one in flight, and one is fed only when every
// lane of the batch is idle, alone (2026-12-09: a scenario fed beside a running exclusive one waited 35 minutes).
func TestFeedRespectsExclusiveScenarios(t *testing.T) {
	setup := func(t *testing.T, ids string) (*Engine, *fakeTr, *Config) {
		cfg := testCfg(t)
		for _, x := range []string{"a0", "x9"} {
			must(t, os.WriteFile(filepath.Join(cfg.ScenariosRoot, x+".yaml"), []byte("id: "+x+"\ncategory: cx\nexclusive: true\n"), 0o644))
		}
		cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
		must(t, os.WriteFile(cfg.JobsFile, []byte("jobs:\n - {id: j, set: main, arm: none, ids: ["+ids+"], shards: 3, clusters: [m1/c1]}\n"), 0o644))
		tr := &fakeTr{}
		return newEngine(t, cfg, tr, "2026-12-08 23:00"), tr, cfg
	}
	ctx := context.Background()

	t.Run("nothing beside an exclusive one in flight", func(t *testing.T) {
		e, tr, _ := setup(t, "a0, a1, b1")
		_, _ = e.Tick(ctx)
		a := e.ownTask("m1", "c1")
		if a == nil || !reflect.DeepEqual(a.Cur, []string{"a0"}) {
			t.Fatalf("the exclusive a0 runs first: %+v", a)
		}
		tr.collect = map[string]string{a.Batch: feedCollect(true, 0, 0, 1, false)}
		_, _ = e.Tick(ctx)
		if len(tr.feeds) != 0 {
			t.Fatalf("nothing is fed beside a0: %q", tr.feeds)
		}
		tr.collect[a.Batch] = feedCollect(true, 0, 0, 2, false, "a0@23:20")
		_, _ = e.Tick(ctx)
		if len(tr.feeds) != 1 || !strings.Contains(tr.feeds[0], "'a1'") || !strings.Contains(tr.feeds[0], "'b1'") {
			t.Fatalf("a0 done: a1 and b1 fed: %q", tr.feeds)
		}
	})

	t.Run("an exclusive one only into an idle batch, alone", func(t *testing.T) {
		e, tr, _ := setup(t, "a1, b1, x9")
		_, _ = e.Tick(ctx)
		a := e.ownTask("m1", "c1")
		tr.collect = map[string]string{a.Batch: feedCollect(true, 0, 0, 1, false)}
		_, _ = e.Tick(ctx)
		if len(tr.feeds) != 1 || !strings.Contains(tr.feeds[0], "'b1'") || strings.Contains(tr.feeds[0], "'x9'") {
			t.Fatalf("b1 fed, not x9: %q", tr.feeds)
		}
		tr.collect[a.Batch] = feedCollect(true, 1, 1, 1, false, "a1@23:05")
		_, _ = e.Tick(ctx)
		if len(tr.feeds) != 1 {
			t.Fatalf("x9 waits while b1 runs: %q", tr.feeds)
		}
		tr.collect[a.Batch] = feedCollect(true, 1, 1, 2, false, "a1@23:05", "b1@23:09")
		_, _ = e.Tick(ctx)
		if len(tr.feeds) != 2 || !strings.Contains(tr.feeds[1], `printf '%s\n' 'x9' >>`) {
			t.Fatalf("every lane idle: x9 fed alone: %q", tr.feeds)
		}
	})
}
