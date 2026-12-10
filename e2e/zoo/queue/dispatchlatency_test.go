package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// clock: a controllable "now" for an engine built by newEngine.
func clockedEngine(t *testing.T, cfg *Config, tr Transport) (*Engine, *time.Time) {
	t.Helper()
	e := newEngine(t, cfg, tr, "2026-12-08 14:00")
	now := tm("2026-12-08 14:00")
	e.now = func() time.Time { return now }
	return e, &now
}

func oneJob(t *testing.T, cfg *Config) {
	t.Helper()
	cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
	must(t, os.WriteFile(cfg.JobsFile, []byte("jobs:\n - {id: j, set: main, arm: none}\n"), 0o644))
}

func TestConfigQuietDefaultsKeepTheOldBehavior(t *testing.T) {
	c := &Config{QuietProbes: 3, PollSeconds: 60}
	if c.quietSeconds() != 120*time.Second {
		t.Errorf("default quiet seconds %v, want (3-1)*60s", c.quietSeconds())
	}
	if c.fastPoll() != 5*time.Second || c.handoffProbes() != 1 {
		t.Errorf("fast %v handoff %d", c.fastPoll(), c.handoffProbes())
	}
	five, zero := 5, 0
	c.QuietSeconds = &five
	if c.quietSeconds() != 5*time.Second {
		t.Error("explicit quiet seconds")
	}
	c.QuietSeconds = &zero
	if c.quietSeconds() != 0 {
		t.Error("an explicit 0 must stay 0, not become the default")
	}
	c.PollSeconds, c.FastPollSeconds = 3, 10
	if c.fastPoll() != 3*time.Second {
		t.Errorf("fast poll must never exceed the poll interval: %v", c.fastPoll())
	}
	c.QuietProbes, c.HandoffProbes = 2, 9
	if c.handoffProbes() != 2 {
		t.Errorf("handoff probes are capped by quiet probes: %d", c.handoffProbes())
	}
}

// A free cluster is taken only when both hold: quiet_probes probes in a row AND quiet_seconds since the first.
func TestQuietNeedsProbesAndSeconds(t *testing.T) {
	cfg := testCfg(t)
	cfg.QuietProbes, cfg.PollSeconds = 2, 1
	ten := 10
	cfg.QuietSeconds = &ten
	oneJob(t, cfg)
	tr := &fakeTr{}
	e, now := clockedEngine(t, cfg, tr)
	ctx := context.Background()
	_, _ = e.Tick(ctx) // probe 1
	*now = now.Add(2 * time.Second)
	_, _ = e.Tick(ctx) // probe 2: the count is met, the seconds are not
	if len(tr.launched) != 0 {
		t.Fatalf("taken after 2s of a 10s quiet window: %v", tr.launched)
	}
	if !e.hot || e.NextDelay() != time.Second { // fast poll is capped by poll_seconds = 1
		t.Errorf("a task waits for a quiet cluster: the next tick must be soon (hot=%v delay=%v)", e.hot, e.NextDelay())
	}
	*now = now.Add(9 * time.Second) // 11s since the first free probe
	_, _ = e.Tick(ctx)
	if len(tr.launched) == 0 {
		t.Fatal("not taken after the quiet window")
	}
}

// A probe that finds the cluster busy restarts the quiet window.
func TestBusyProbeRestartsQuietWindow(t *testing.T) {
	cfg := testCfg(t)
	cfg.QuietProbes, cfg.PollSeconds = 1, 1
	five := 5
	cfg.QuietSeconds = &five
	oneJob(t, cfg)
	tr := &fakeTr{probe: map[string]string{"m1": "hold=0\nfree_mb=8000\nload=0.5\nrunners=1\nlocks=0\n", "m2": "hold=1\nfree_mb=8000\nload=0\nrunners=0\nlocks=0\n"}}
	e, now := clockedEngine(t, cfg, tr)
	ctx := context.Background()
	_, _ = e.Tick(ctx)
	if ms := e.st.Machines["m1/c1"]; ms.Free || !ms.FreeSince.IsZero() || ms.Quiet != 0 {
		t.Fatalf("busy cluster kept a free-since time: %+v", ms)
	}
	tr.probe["m1"] = "hold=0\nfree_mb=8000\nload=0.5\nrunners=0\nlocks=0\n"
	*now = now.Add(100 * time.Second)
	_, _ = e.Tick(ctx) // free for the first time now
	if len(tr.launched) != 0 {
		t.Fatalf("a window that began just now must not be satisfied by the busy time before it: %v", tr.launched)
	}
	*now = now.Add(6 * time.Second)
	_, _ = e.Tick(ctx)
	if len(tr.launched) != 1 {
		t.Fatalf("launched %v", tr.launched)
	}
}

// After this controller's own batch ended, one free probe is enough.
func TestHandoffAfterOwnBatch(t *testing.T) {
	cfg := testCfg(t)
	cfg.QuietProbes, cfg.PollSeconds = 3, 60
	cfg.Machines = cfg.Machines[:1]
	cfg.Machines[0].Clusters[0].Lanes = 1
	e, now := clockedEngine(t, cfg, &fakeTr{})
	m := &cfg.Machines[0]
	cl := &m.Clusters[0]
	e.release(m, cl)
	ms := e.st.Machines["m1/c1"]
	if ms.Quiet != 2 || ms.Free || !e.hot {
		t.Fatalf("after release: %+v hot=%v", ms, e.hot)
	}
	// the next probe finds it free: Quiet 3 of 3, and the quiet seconds are already counted
	ms.Free, ms.Quiet = true, ms.Quiet+1
	if !e.quietEnough(ms) {
		t.Errorf("one free probe after our own batch must be enough (since %v now %v)", ms.FreeSince, *now)
	}
	// a cold cluster (never released) is not quiet on its first probe
	cold := &MachineState{Free: true, Quiet: 1, FreeSince: *now}
	if e.quietEnough(cold) {
		t.Error("a cold cluster after one probe must wait for the window")
	}
}

func TestNextDelayAndWaker(t *testing.T) {
	cfg := testCfg(t)
	cfg.PollSeconds, cfg.FastPollSeconds = 60, 4
	e := newEngine(t, cfg, &fakeTr{}, "2026-12-08 14:00")
	if e.NextDelay() != 60*time.Second {
		t.Errorf("idle delay %v", e.NextDelay())
	}
	e.hot = true
	if e.NextDelay() != 4*time.Second {
		t.Errorf("hot delay %v", e.NextDelay())
	}

	dir := t.TempDir()
	jobs := filepath.Join(dir, "jobs.yaml")
	must(t, os.WriteFile(jobs, []byte("jobs: []\n"), 0o644))
	w := newWaker(jobs, dir)
	w.step = 10 * time.Millisecond
	w.mark()
	if w.pending() {
		t.Fatal("pending with nothing to do")
	}
	// the jobs file changes
	later := time.Now().Add(5 * time.Second)
	must(t, os.Chtimes(jobs, later, later))
	if !w.pending() {
		t.Error("a changed jobs file must wake the controller")
	}
	w.mark()
	if w.pending() {
		t.Error("marked again: nothing pending")
	}
	// a kick file wakes once and is consumed
	must(t, os.WriteFile(filepath.Join(dir, "KICK"), nil, 0o644))
	if !w.pending() || w.pending() {
		t.Error("KICK must wake exactly once")
	}
	// a stop request and a cancel request
	must(t, os.WriteFile(filepath.Join(dir, "STOP"), nil, 0o644))
	if !w.pending() {
		t.Error("STOP must wake")
	}
	must(t, os.Remove(filepath.Join(dir, "STOP")))
	must(t, os.MkdirAll(cancelDir(dir), 0o755))
	if w.pending() {
		t.Error("an empty cancel dir is nothing")
	}
	must(t, os.WriteFile(filepath.Join(cancelDir(dir), "job1"), nil, 0o644))
	if !w.pending() {
		t.Error("a cancel request must wake")
	}
	must(t, os.Remove(filepath.Join(cancelDir(dir), "job1")))

	// wait returns early on a wake and on the deadline, and false once the context is done
	w.mark()
	go func() {
		time.Sleep(50 * time.Millisecond)
		_ = os.WriteFile(filepath.Join(dir, "KICK"), nil, 0o644)
	}()
	t0 := time.Now()
	if woken, alive := w.wait(context.Background(), 5*time.Second); !woken || !alive || time.Since(t0) > 2*time.Second {
		t.Errorf("wait did not wake on KICK (%v)", time.Since(t0))
	}
	t0 = time.Now()
	if woken, alive := w.wait(context.Background(), 60*time.Millisecond); woken || !alive || time.Since(t0) < 50*time.Millisecond {
		t.Errorf("wait must run out its time without a wake (woken=%v, %v)", woken, time.Since(t0))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, alive := w.wait(ctx, time.Second); alive {
		t.Error("wait must report a done context")
	}
}

// A batch that ended is noticed by a light tick, folded in, its cluster released, and the full tick is asked for.
func TestLightTickFindsTheEndOfABatch(t *testing.T) {
	cfg := testCfg(t)
	cfg.Machines = cfg.Machines[:1]
	cfg.RunningPollSeconds = 5
	cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
	must(t, os.WriteFile(cfg.JobsFile, []byte("jobs:\n - {id: j, set: main, arm: none, ids: [a1], max_reruns: 0}\n"), 0o644))
	tr := &fakeTr{}
	e, _ := clockedEngine(t, cfg, tr)
	ctx := context.Background()
	if _, err := e.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	task := e.ownTask("m1", "c1")
	if task == nil {
		t.Fatalf("not started: %v", tr.launched)
	}
	if !e.hasRunning() {
		t.Fatal("hasRunning")
	}
	// the batch is still running: a light tick changes nothing and does not ask for a full tick
	tr.collect = map[string]string{task.Batch: feedCollect(true, 0, 0, 0, false, "a1@23:00")}
	if hot, err := e.TickLight(ctx); err != nil || hot {
		t.Fatalf("running batch: hot=%v err=%v", hot, err)
	}
	if e.ownTask("m1", "c1") == nil {
		t.Fatal("the task must still be running")
	}
	// the batch ended
	tr.collect = map[string]string{task.Batch: feedCollect(false, 0, 0, 0, false, "a1@23:00")}
	e.coll = nil
	hot, err := e.TickLight(ctx)
	if err != nil || !hot {
		t.Fatalf("ended batch: hot=%v err=%v", hot, err)
	}
	if e.ownTask("m1", "c1") != nil {
		t.Fatal("the task must have ended")
	}
	if ms := e.st.Machines["m1/c1"]; ms == nil || ms.Free || ms.Quiet != cfg.quietProbes()-cfg.handoffProbes() {
		t.Errorf("the cluster must be released with the handoff credit: %+v", ms)
	}
	// a stop request is left to the full tick
	must(t, os.MkdirAll(cfg.StateDir, 0o755))
	must(t, os.WriteFile(filepath.Join(cfg.StateDir, "STOP"), nil, 0o644))
	if hot, _ := e.TickLight(ctx); !hot {
		t.Error("a stop request must ask for the full tick")
	}
}

func TestRunningPollConfig(t *testing.T) {
	c := &Config{}
	if c.runningPoll() != 0 {
		t.Error("off by default")
	}
	c.RunningPollSeconds = 7
	if c.runningPoll() != 7*time.Second {
		t.Error("7 s")
	}
}
