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
 - {id: j, set: main, arm: none, ids: [a1, b1], repeat: 2, clusters: [m1/c1]}
 - {id: other, set: main, arm: none, ids: [a2], priority: 5, clusters: [m1/c1]}
`), 0o644))
	tr := &fakeTr{}
	e := newEngine(t, cfg, tr, "2026-12-08 23:00")
	ctx := context.Background()
	_, _ = e.Tick(ctx)
	a := e.ownTask("m1", "c1")
	if a == nil || a.ID != "j#1#0" || !sameSet(a.Cur, "a1", "b1") {
		t.Fatalf("task A should run first: %+v", a)
	}
	b := e.st.Jobs["j"].Tasks[1]
	other := e.st.Jobs["other"].Tasks[0]

	// 1. A runs a1 on lane 1; b1 is done and lane 2 idle: A's b1 is folded at once and B's b1 is fed (B's a1 is not:
	// a1 is in flight in this batch, and results.json keeps one result per id)
	tr.collect = map[string]string{a.Batch: feedCollect(true, 0, 0, 1, false, "b1@23:00")}
	_, _ = e.Tick(ctx)
	if a.Scenarios["b1"].Status != ScOK || !reflect.DeepEqual(a.Cur, []string{"a1"}) || a.Status != TaskRunning {
		t.Fatalf("A: b1 folded early, still running: cur %v %+v", a.Cur, a.Scenarios["b1"])
	}
	if len(tr.feeds) != 1 || !strings.Contains(tr.feeds[0], "/queue/"+a.Batch+"/feed") {
		t.Fatalf("one feed script for A's batch: %q", tr.feeds)
	}
	if !strings.Contains(tr.feeds[0], "'b1'") || strings.Contains(tr.feeds[0], "'a1'") || strings.Contains(tr.feeds[0], "'a2'") {
		t.Errorf("b1 of B is fed (a1 is in flight in this batch, a2 is another job's): %q", tr.feeds[0])
	}
	if b.Status != TaskRunning || b.Host != a.ID || b.Batch != a.Batch || b.Machine != "m1" || b.Cluster != "c1" || !reflect.DeepEqual(b.Cur, []string{"b1"}) {
		t.Fatalf("B runs in A's batch: %+v", b)
	}
	if !reflect.DeepEqual(a.Fed, []string{b.ID}) {
		t.Errorf("A records the fed task: %v", a.Fed)
	}

	// 2. the line is not taken yet: nothing more is fed; A's old b1 result is not taken as B's
	tr.collect[a.Batch] = feedCollect(true, 1, 0, 1, false, "b1@23:00")
	_, _ = e.Tick(ctx)
	if len(tr.feeds) != 1 || b.Scenarios["b1"].Status != ScPending {
		t.Fatalf("unconsumed line: no more feed (%d) and B's b1 pending (%s)", len(tr.feeds), b.Scenarios["b1"].Status)
	}

	// 3. B's b1 ran (new result) and a1 of A finished, lane free: both folded; B's a1 is fed now
	tr.collect[a.Batch] = feedCollect(true, 1, 1, 1, false, "b1@23:05", "a1@23:01")
	_, _ = e.Tick(ctx)
	if b.Scenarios["b1"].Status != ScOK || a.Scenarios["a1"].Status != ScOK || a.Status != TaskRunning {
		t.Fatalf("B b1 %s, A a1 %s, A %s", b.Scenarios["b1"].Status, a.Scenarios["a1"].Status, a.Status)
	}
	if len(tr.feeds) != 2 || !strings.Contains(tr.feeds[1], "'a1'") || !reflect.DeepEqual(b.Cur, []string{"a1"}) {
		t.Fatalf("B's a1 fed: %q cur %v", tr.feeds, b.Cur)
	}

	// 4. B's a1 done while the batch lives: B is done; the other lane is idle too and the job has nothing left: END
	tr.collect[a.Batch] = feedCollect(true, 2, 2, 2, false, "b1@23:05", "a1@23:07")
	_, _ = e.Tick(ctx)
	if b.Status != TaskDone || b.Host != "" || b.Scenarios["a1"].Status != ScOK {
		t.Fatalf("B done while A's batch lives: %s %+v", b.Status, b.Scenarios["a1"])
	}
	if len(tr.feeds) != 3 || !strings.Contains(tr.feeds[2], "'END'") {
		t.Fatalf("END expected: %q", tr.feeds)
	}
	if other.Status != TaskPending || other.Attempt != 0 {
		t.Errorf("another job is never fed: %+v", other)
	}

	// 5. END taken, the batch ends: A done, archived with B listed; the cluster is free and the other job starts
	tr.collect[a.Batch] = feedCollect(false, 3, 3, 2, true, "b1@23:05", "a1@23:07")
	_, _ = e.Tick(ctx)
	if a.Status != TaskDone || b.Status != TaskDone {
		t.Fatalf("A %s B %s", a.Status, b.Status)
	}
	readme, _ := os.ReadFile(filepath.Join(cfg.StateDir, "results", "README.md"))
	if !strings.Contains(string(readme), "fed="+b.ID) {
		t.Errorf("archive line lists the fed task: %s", readme)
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
