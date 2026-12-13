package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

func tm(s string) time.Time {
	t, err := time.Parse("2006-01-02 15:04 -0700", s+" +0900") // JST
	if err != nil {
		panic(err)
	}
	return t
}

func jstWindow(t *testing.T) Window {
	t.Helper()
	w, err := ParseWindow("22:00", "08:00", "Asia/Tokyo")
	if err != nil {
		t.Skip("no tz database:", err)
	}
	return w
}

func TestWindowContains(t *testing.T) {
	w := jstWindow(t)
	for at, want := range map[string]bool{
		"2026-12-08 21:59": false, "2026-12-08 22:00": true, "2026-12-08 23:30": true, "2026-12-09 00:00": true,
		"2026-12-09 07:59": true, "2026-12-09 08:00": false, "2026-12-09 12:00": false,
	} {
		if got := w.Contains(tm(at)); got != want {
			t.Errorf("%s: got %v want %v", at, got, want)
		}
	}
	// the same instant given in UTC is judged in the window's zone
	if !w.Contains(tm("2026-12-08 23:00").UTC()) {
		t.Error("UTC instant of 23:00 JST should be inside")
	}
}

func TestWindowOverlapAndClass(t *testing.T) {
	w := jstWindow(t)
	if got := w.Overlap(tm("2026-12-08 21:30"), tm("2026-12-08 22:30")); got != 30*time.Minute {
		t.Errorf("straddling the start: %v", got)
	}
	if got := w.Overlap(tm("2026-12-08 07:30"), tm("2026-12-08 08:30")); got != 30*time.Minute {
		t.Errorf("straddling the end: %v", got)
	}
	if got := w.Overlap(tm("2026-12-08 10:00"), tm("2026-12-08 20:00")); got != 0 {
		t.Errorf("daytime: %v", got)
	}
	if got := w.Overlap(tm("2026-12-08 20:00"), tm("2026-12-09 10:00")); got != 10*time.Hour {
		t.Errorf("whole night: %v", got)
	}
	for _, c := range []struct{ a, b, want string }{
		{"2026-12-08 23:00", "2026-12-08 23:40", "night"},
		{"2026-12-08 12:00", "2026-12-08 12:40", "day"},
		{"2026-12-08 21:50", "2026-12-08 22:20", "mixed"},
	} {
		if got := w.Class(tm(c.a), tm(c.b)); got != c.want {
			t.Errorf("%s-%s: %s want %s", c.a, c.b, got, c.want)
		}
	}
	if _, err := ParseWindow("08:00", "08:00", "Asia/Tokyo"); err == nil {
		t.Error("equal start and end must be refused")
	}
	if _, err := ParseWindow("8", "09:00", "Asia/Tokyo"); err == nil {
		t.Error("bad time must be refused")
	}
}

func TestSplitMatchesZooSplit(t *testing.T) {
	items, err := LoadScenarios("../scenarios/heldout")
	if err != nil {
		t.Fatal(err)
	}
	// expected output of the original zoo-split.py (a,b and a,b,w) on this set
	two := map[string][]string{
		"a": strings.Fields("init-container-crash api-scaled-to-zero netpol-blocks-postgres readiness-probe-wrong node-selector-nonexistent secret-password-corrupted service-target-port-wrong requests-too-large hpa-max-too-low"),
		"b": strings.Fields("init-container-hang db-connection-exhaustion dns-policy-none anti-affinity-unschedulable worker-bad-command service-selector-wrong pvc-missing worker-db-partition resource-quota-exhausted"),
	}
	three := map[string][]string{
		"a": strings.Fields("init-container-crash dns-policy-none node-selector-nonexistent worker-bad-command service-target-port-wrong resource-quota-exhausted hpa-max-too-low"),
		"b": strings.Fields("init-container-hang db-connection-exhaustion netpol-blocks-postgres readiness-probe-wrong pvc-missing worker-db-partition"),
		"w": strings.Fields("secret-password-corrupted api-scaled-to-zero service-selector-wrong anti-affinity-unschedulable requests-too-large"),
	}
	if got := Split(items, []string{"a", "b"}); !reflect.DeepEqual(got, two) {
		t.Errorf("N=2: %v", got)
	}
	if got := Split(items, []string{"a", "b", "w"}); !reflect.DeepEqual(got, three) {
		t.Errorf("N=3: %v", got)
	}
}

func TestSplitProperties(t *testing.T) {
	items := []ScItem{{"c1", "none", false}, {"x3", "x", false}, {"x1", "x", false}, {"x2", "x", true}, {"y1", "y", false}}
	for n := 1; n <= 5; n++ {
		l := ShardLabels(n)
		a, b := Split(items, l), Split(items, l)
		if !reflect.DeepEqual(a, b) {
			t.Fatalf("N=%d not deterministic", n)
		}
		seen := map[string]int{}
		for _, ids := range a {
			for _, id := range ids {
				seen[id]++
			}
		}
		if len(seen) != len(items) {
			t.Errorf("N=%d: every scenario exactly once, got %v", n, seen)
		}
		for id, c := range seen {
			if c != 1 {
				t.Errorf("N=%d: %s dealt %d times", n, id, c)
			}
		}
	}
	// exclusive scenarios run last on their shard
	one := Split(items, ShardLabels(1))["s0"]
	if one[len(one)-1] != "x2" {
		t.Errorf("exclusive last: %v", one)
	}
	// a category of two or more reaches every shard (N=2)
	two := Split(items, ShardLabels(2))
	hasAny := func(ids []string) bool {
		for _, i := range ids {
			if strings.HasPrefix(i, "x") {
				return true
			}
		}
		return false
	}
	if !hasAny(two["s0"]) || !hasAny(two["s1"]) {
		t.Errorf("category x not on both shards: %v", two)
	}
}

func testCfg(t *testing.T) *Config {
	t.Helper()
	dir := t.TempDir()
	sc := filepath.Join(dir, "sc")
	for _, id := range []string{"a1", "a2", "b1", "b2"} {
		cat := "ca"
		if id[0] == 'b' {
			cat = "cb"
		}
		must(t, os.MkdirAll(sc, 0o755))
		must(t, os.WriteFile(filepath.Join(sc, id+".yaml"), []byte("id: "+id+"\ncategory: "+cat+"\n"), 0o644))
	}
	must(t, os.MkdirAll(filepath.Join(sc, "exam"), 0o755))
	must(t, os.WriteFile(filepath.Join(sc, "exam", "z1.yaml"), []byte("id: z1\ncategory: cz\n"), 0o644))
	cfg := &Config{StateDir: filepath.Join(dir, "state"), ScenariosRoot: sc, QuietProbes: 1, PollSeconds: 1,
		Night: Night{"22:00", "08:00", "Asia/Tokyo"}, DenyModels: []string{"banned-model"},
		Sets: map[string]SetDef{"exam": {Blind: true}},
		Machines: []Machine{
			{Label: "m1", Repo: "~/r", Keys: map[string]Key{"k": {File: "~/k.env", Var: "K"}}, Guard: Guard{MinFreeMemMB: 1000},
				Clusters: []Cluster{{Name: "c1", WorkDir: "~/w1", Lanes: 2, NoModelConfig: "~/nm.yaml", GitopsTag: "baseline", LedgerBase: "ledger-base"}}},
			{Label: "m2", Repo: "~/r", Keys: map[string]Key{"k": {File: "~/k2.env"}}, Clusters: []Cluster{{Name: "c1", WorkDir: "~/w2", Lanes: 1, NoModelConfig: "~/nm.yaml", GitopsTag: "baseline"}}},
		}}
	return cfg
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func arm(model string) Arm { return Arm{Backend: "openai", URL: "http://x", Model: model, Key: "k"} }

func job(id, set string, mut func(*Job)) Job {
	j := Job{ID: id, Set: set, Arm: arm("m")}
	j.defaults()
	if mut != nil {
		mut(&j)
	}
	return j
}

func TestPlanTasksAndShards(t *testing.T) {
	items := []ScItem{{"a1", "ca", false}, {"a2", "ca", false}, {"b1", "cb", false}, {"b2", "cb", false}}
	j := job("j", "main", func(j *Job) { j.Repeat = 2; j.Shards = 2 })
	ts := PlanTasks(j, items)
	if len(ts) != 4 {
		t.Fatalf("repeat x shards = 4 tasks, got %d", len(ts))
	}
	// every repeat of a shard holds the same scenarios (same comparison)
	if !reflect.DeepEqual(ts[0].Order, ts[2].Order) || !reflect.DeepEqual(ts[1].Order, ts[3].Order) {
		t.Errorf("repeats differ: %v", ts)
	}
	if got := PlanTasks(job("o", "main", func(j *Job) { j.IDs = []string{"a1", "b2"} }), items)[0].Order; len(got) != 2 {
		t.Errorf("ids subset: %v", got)
	}
}

func sameSet(got []string, want ...string) bool {
	g := append([]string(nil), got...)
	sort.Strings(g)
	sort.Strings(want)
	return reflect.DeepEqual(g, want)
}

func okRes(sec float64, in, out int) AttemptResult {
	return AttemptResult{Present: true, DurSec: sec, TokensIn: in, TokensOut: out, Calls: 2, Started: tm("2026-12-08 23:00"), Model: "m"}
}

func TestReconcileRerunsInvalidOnSameTask(t *testing.T) {
	w := jstWindow(t)
	ts := PlanTasks(job("j", "main", nil), []ScItem{{"a1", "ca", false}, {"a2", "ca", false}, {"b1", "cb", false}, {"b2", "cb", false}})
	task := ts[0]
	task.Machine = "m1"
	task.Cur = append([]string(nil), task.Order...)
	res := map[string]AttemptResult{
		"a1": okRes(100, 10, 5),
		"a2": {Present: true, Invalid: "baseline not quiet", DurSec: 30},
		"b1": {Present: true, DurSec: 60, Outage: 3, TokensIn: 7, TokensOut: 1}, // 429s: not scored
		"b2": {Present: true, DurSec: 60, Hold: true},
	}
	todo := task.Reconcile(res, true, 2, w)
	if !sameSet(todo, "a2", "b1", "b2") || task.Status != TaskPending {
		t.Fatalf("todo %v status %s", todo, task.Status)
	}
	if sc := task.Scenarios["a1"]; sc.Status != ScOK || sc.TokensIn != 10 || sc.Window != "night" || sc.Machine != "m1" {
		t.Errorf("a1: %+v", sc)
	}
	if sc := task.Scenarios["b1"]; sc.Status != ScInvalid || sc.WastedIn != 7 || sc.TokensIn != 0 {
		t.Errorf("b1 must not be scored but its tokens are kept as waste: %+v", sc)
	}
	// the outage does not count against a no-model arm
	if r := (AttemptResult{Present: true, Outage: 5}); r.InvalidReason(false) != "" || r.InvalidReason(true) == "" {
		t.Error("outage only invalidates model arms")
	}
	// rerun: a2 ok now, b1 ok, b2 missing again; third attempt exhausts the reruns of b2
	task.Cur = todo
	todo = task.Reconcile(map[string]AttemptResult{"a2": okRes(50, 1, 1), "b1": okRes(50, 2, 2), "b2": {}}, true, 2, w)
	if !reflect.DeepEqual(todo, []string{"b2"}) {
		t.Fatalf("second round: %v", todo)
	}
	task.Cur = todo
	todo = task.Reconcile(map[string]AttemptResult{"b2": {}}, true, 2, w)
	if len(todo) != 0 || task.Status != TaskIncomplete || task.Scenarios["b2"].Status != ScFinalInvalid || task.Scenarios["b2"].Attempts != 3 {
		t.Fatalf("after max reruns: %v %s %+v", todo, task.Status, task.Scenarios["b2"])
	}
}

func TestReconcileStoppedScenariosUseNoAttempt(t *testing.T) {
	w := jstWindow(t)
	task := PlanTasks(job("j", "main", nil), []ScItem{{"a1", "ca", false}, {"a2", "ca", false}})[0]
	task.Cur = []string{"a1", "a2"}
	todo := task.Reconcile(map[string]AttemptResult{"a1": okRes(10, 1, 1), "a2": {Unrun: true}}, false, 0, w)
	if !reflect.DeepEqual(todo, []string{"a2"}) || task.Scenarios["a2"].Attempts != 0 || task.Status != TaskPending {
		t.Errorf("%v %+v", todo, task.Scenarios["a2"])
	}
	task.Cur = todo
	task.Reconcile(map[string]AttemptResult{"a2": okRes(10, 1, 1)}, false, 0, w)
	if task.Status != TaskDone {
		t.Errorf("status %s", task.Status)
	}
}

func newEngine(t *testing.T, cfg *Config, tr Transport, now string) *Engine {
	t.Helper()
	e, err := NewEngine(cfg, tr, func(string, ...any) {})
	must(t, err)
	e.win = jstWindow(t)
	e.now = func() time.Time { return tm(now) }
	e.busy = func(string) bool { return false }
	e.pause = func(context.Context, time.Duration) {}
	return e
}

type fakeTr struct {
	probe    map[string]string // machine label -> probe output
	launched []string          // machine/batch
	scripts  []string
	collect  map[string]string // batch -> collect output
	feeds    []string          // feed scripts sent
}

func (f *fakeTr) Run(_ context.Context, m *Machine, s string) (string, error) {
	f.scripts = append(f.scripts, s)
	switch {
	case strings.Contains(s, "echo \"@@STATUS\""):
		for b, out := range f.collect {
			if strings.Contains(s, "/queue/"+b+"'") {
				return out, nil
			}
		}
		return "@@STATUS\nrc=\nalive=1\n@@END\n", nil
	case strings.Contains(s, "free_mb="):
		if o, ok := f.probe[m.Label]; ok {
			return o, nil
		}
		return "hold=0\nfree_mb=8000\nload=0.5\nrunners=0\nlocks=0\n", nil
	case strings.Contains(s, "/feed\"; [ -f"):
		f.feeds = append(f.feeds, s)
		return "fed\n", nil
	case strings.Contains(s, "kill -TERM"):
		return "killed\n", nil
	case strings.Contains(s, "queue-sets") || strings.Contains(s, "ZQ_EOF_RUN"):
		f.launched = append(f.launched, m.Label)
		return "started\n", nil
	}
	return "", nil
}

func TestDispatchWindowPinPriorityAndIdle(t *testing.T) {
	cfg := testCfg(t)
	jobsYAML := `jobs:
 - {id: night-job, set: main, priority: 1, window: night, arm: {backend: openai, url: http://x, model: m, key: k}}
 - {id: day-job, set: main, priority: 2, arm: none}
`
	cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
	must(t, os.WriteFile(cfg.JobsFile, []byte(jobsYAML), 0o644))
	tr := &fakeTr{}
	e := newEngine(t, cfg, tr, "2026-12-08 14:00") // daytime
	if _, err := e.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	// by day the night job waits; the day job (arm none) takes m1/c1 (first in order); m2 has nothing else to take
	if n := e.ownTask("m1", "c1"); n == nil || n.Job != "day-job" {
		t.Fatalf("m1 should run the day job, got %+v", n)
	}
	if n := e.ownTask("m2", "c1"); n != nil {
		t.Fatalf("m2 must not take a second task of the same unit... got %+v", n)
	}
	if e.st.Pins["day-job#0"] != "m1" {
		t.Errorf("unit pinned: %v", e.st.Pins)
	}
	if e.st.JobStatus("night-job") != "pending" {
		t.Errorf("night job status %s", e.st.JobStatus("night-job"))
	}
	if !strings.Contains(e.idle["m2/c1"], "night-only tasks waiting for the window: 1") {
		t.Errorf("idle message: %q", e.idle["m2/c1"])
	}
	// the launch script carries no secret and the key only as a file path
	for _, s := range tr.scripts {
		if strings.Contains(s, "OPENAI_API_KEY=") && strings.Contains(s, "sk-") {
			t.Error("secret in script")
		}
	}
	// at night the night job is taken by the other machine
	e2 := newEngine(t, cfg, &fakeTr{}, "2026-12-08 23:30")
	e2.st = e.st
	e2.st.Machines = map[string]*MachineState{}
	// free m1 for the test: mark its task done
	e.ownTask("m1", "c1").Status = TaskDone
	if _, err := e2.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := e2.ownTask("m1", "c1"); n == nil || n.Job != "night-job" {
		t.Errorf("at night m1 should take the night job (priority 1), got %+v", n)
	}
}

func TestDispatchHonorsBusyHoldAndGuards(t *testing.T) {
	g := Guard{MinFreeMemMB: 1000, MaxLoad: 4}
	for _, c := range []struct {
		p    Probe
		busy bool
		want string
	}{
		{Probe{FreeMB: 8000}, false, "free"},
		{Probe{FreeMB: 8000, Runners: 1}, false, "busy"},
		{Probe{FreeMB: 8000, Locks: 1}, false, "busy"},
		{Probe{FreeMB: 8000, BusyCmd: true}, false, "busy"},
		{Probe{FreeMB: 8000, Unhealthy: true}, false, "unhealthy"},
		{Probe{FreeMB: 8000}, true, "busy"},
		{Probe{FreeMB: 8000, Hold: true}, false, "hold"},
		{Probe{FreeMB: 500}, false, "memory"},
		{Probe{FreeMB: 8000, Load: 9}, false, "load"},
	} {
		free, why := Judge(c.p, g, c.busy)
		if (c.want == "free") != free || (!free && !strings.Contains(why, c.want)) {
			t.Errorf("%+v busy=%v: %v %q", c.p, c.busy, free, why)
		}
	}
	// quiet probes: a cluster must look free N times in a row before it is taken
	cfg := testCfg(t)
	cfg.QuietProbes = 2
	zero := 0
	cfg.QuietSeconds = &zero // the count alone (the clock of this test is frozen); the seconds are tested in dispatchlatency_test.go
	cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
	must(t, os.WriteFile(cfg.JobsFile, []byte("jobs:\n - {id: j, set: main, arm: none}\n"), 0o644))
	tr := &fakeTr{}
	e := newEngine(t, cfg, tr, "2026-12-08 14:00")
	_, _ = e.Tick(context.Background())
	if len(tr.launched) != 0 {
		t.Fatal("started after one free probe")
	}
	_, _ = e.Tick(context.Background())
	if len(tr.launched) != 1 {
		t.Fatalf("launched %v", tr.launched)
	}
}

func TestBlindExamLedger(t *testing.T) {
	cfg := testCfg(t)
	led, _ := LoadLedger(cfg.StateDir)
	if err := cfg.CheckJob(job("e", "exam", nil), led); err == nil || !strings.Contains(err.Error(), "blind") {
		t.Fatalf("blind set without exam: true must be refused: %v", err)
	}
	ex := job("e1", "exam", func(j *Job) { j.Exam = true })
	if err := cfg.CheckJob(ex, led); err != nil {
		t.Fatalf("exam job: %v", err)
	}
	must(t, led.Claim("exam", "e1", tm("2026-12-08 12:00")))
	led2, _ := LoadLedger(cfg.StateDir) // survives a restart
	if led2.Find("exam") == nil {
		t.Fatal("ledger not persisted")
	}
	if err := cfg.CheckJob(ex, led2); err != nil {
		t.Errorf("the same job may go on (more tasks, restart): %v", err)
	}
	other := job("e2", "exam", func(j *Job) { j.Exam = true })
	if err := cfg.CheckJob(other, led2); err == nil || !strings.Contains(err.Error(), "already run") {
		t.Errorf("a second job on a blind set must be refused: %v", err)
	}
	if err := led2.Claim("exam", "e2", tm("2026-12-09 12:00")); err == nil {
		t.Error("claim by a second job must fail")
	}
}

func TestCheckJobRefusals(t *testing.T) {
	cfg := testCfg(t)
	led, _ := LoadLedger(cfg.StateDir)
	if err := cfg.CheckJob(job("x", "main", func(j *Job) { j.Arm = arm("banned-model") }), led); err == nil {
		t.Error("denied model must be refused")
	}
	if err := cfg.CheckJob(job("x", "main", func(j *Job) { j.Window = "sometimes" }), led); err == nil {
		t.Error("bad window")
	}
	if err := cfg.CheckJob(job("x", "main", func(j *Job) { j.Arm = Arm{Model: "m"} }), led); err == nil {
		t.Error("arm without backend")
	}
	if err := cfg.CheckJob(job("x", "main", func(j *Job) { j.Arm = Arm{None: true} }), led); err != nil {
		t.Error(err)
	}
}

func TestJobStatusDependsOn(t *testing.T) {
	cfg := testCfg(t)
	st := NewState()
	led, _ := LoadLedger(cfg.StateDir)
	st.Sync(cfg, []Job{job("a", "main", nil), job("b", "main", func(j *Job) { j.DependsOn = []string{"a"} }),
		job("c", "main", func(j *Job) { j.Disabled = true })}, led, func(string) ([]ScItem, error) {
		return []ScItem{{"a1", "ca", false}}, nil
	})
	if st.JobStatus("b") != "blocked" || st.JobStatus("a") != "pending" || st.JobStatus("c") != "disabled" {
		t.Fatalf("%s %s %s", st.JobStatus("a"), st.JobStatus("b"), st.JobStatus("c"))
	}
	for _, tk := range st.Jobs["a"].Tasks {
		tk.Status = TaskDone
	}
	if st.JobStatus("a") != "done" || st.JobStatus("b") != "pending" {
		t.Errorf("after a: %s %s", st.JobStatus("a"), st.JobStatus("b"))
	}
	st.Jobs["a"].Tasks[0].Status = TaskIncomplete
	if st.JobStatus("a") != "done-with-invalid" {
		t.Error(st.JobStatus("a"))
	}
}

func TestLaunchScriptHasNoSecretAndParses(t *testing.T) {
	cfg := testCfg(t)
	m, cl := &cfg.Machines[0], &cfg.Machines[0].Clusters[0]
	j := job("j", "main", func(j *Job) {
		j.Env = map[string]string{"ZOO_EVIDENCE": "off"}
		j.Arm.ReasoningEffort = "none"
	})
	p := Plan{Job: j, Machine: m, Cluster: cl, Batch: "j-r1s0-a1", IDs: []string{"a1", "a2"}, Lanes: 2}
	s, err := p.LaunchScript()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"export ZQ_KEYFILE='~/k.env'", "export ZQ_ENV_LINES='ZOO_EVIDENCE=off'", "ZQ_IDS='a1 a2'", "ZQ_LEDGER_BASE='ledger-base'"} {
		if !strings.Contains(s, want) {
			t.Errorf("launch script lacks %s", want)
		}
	}
	env, _ := p.BatchEnv()
	for k, v := range env {
		if strings.Contains(k, "API_KEY") || strings.Contains(v, "sk-") {
			t.Errorf("env %s must not carry a secret", k)
		}
	}
	bad := job("b", "main", func(j *Job) { j.Env = map[string]string{"x y": "1"} })
	if _, err := (Plan{Job: bad, Machine: m, Cluster: cl}).LaunchScript(); err == nil {
		t.Error("odd env name must be rejected")
	}
	if _, err := (Plan{Job: job("k", "main", func(j *Job) { j.Arm.Key = "nokey" }), Machine: m, Cluster: cl}).LaunchScript(); err == nil {
		t.Error("missing key on the machine must be an error")
	}
	if bash, err := exec.LookPath("bash"); err == nil {
		for _, sc := range []string{s, ProbeScript(cl), CollectScript(cl, "b"), StopScript(cl, "b"), script("batch.sh")} {
			c := exec.Command(bash, "-n")
			c.Stdin = strings.NewReader(script("common.sh") + sc)
			if out, err := c.CombinedOutput(); err != nil {
				t.Errorf("bash -n: %v %s", err, out)
			}
		}
	}
}

func TestRedact(t *testing.T) {
	for _, s := range []string{"key sk-abcdefgh12345678 here", "OPENAI_API_KEY=abc123 rest", "token=xyz"} {
		if got := redact(s); strings.Contains(got, "abc123") || strings.Contains(got, "sk-abcdefgh") || strings.Contains(got, "xyz") {
			t.Errorf("not redacted: %q", got)
		}
	}
}

const collectOut = `@@STATUS
rc=0
alive=0
chunks=2
@@META
gitops=abc1234/1c code=def5678 key=set
@@CHUNKS
c001 rc=0 hold=0 ids=a1,a2
c002 rc=0 hold=1 ids=b1
@@OUTAGE
a1 0
a2 2
b1 0
@@UNRUN
b2
@@LOG
batch end rc=0
@@RESULTS
{"results":[{"id":"a1","started":"2026-12-08T23:00:00+09:00","duration_s":120,"incidents":[{"model":"m","tokens_in":10,"tokens_out":4,"ai_calls":2},{"tokens_in":5,"tokens_out":1,"ai_calls":1}]},
{"id":"a2","started":"2026-12-08T23:10:00+09:00","duration_s":90,"invalid":"inject: x"}]}
@@RESULTS
{"results":[{"id":"b1","started":"2026-12-08T23:20:00+09:00","duration_s":60}]}
@@END
`

func TestParseCollectAndAttemptResults(t *testing.T) {
	c, err := ParseCollect(collectOut)
	if err != nil {
		t.Fatal(err)
	}
	if c.RC != "0" || c.Alive || len(c.Chunks) != 2 || !c.Chunks[1].Hold || c.Meta == "" {
		t.Fatalf("%+v", c)
	}
	r := c.AttemptResults([]string{"a1", "a2", "b1", "b2"})
	if a := r["a1"]; !a.Present || a.TokensIn != 15 || a.TokensOut != 5 || a.Calls != 3 || a.Model != "m" || a.InvalidReason(true) != "" {
		t.Errorf("a1 %+v", a)
	}
	if r["a2"].InvalidReason(true) == "" {
		t.Error("a2 is invalid (runner flag and outage lines)")
	}
	if r["b1"].InvalidReason(true) == "" || !strings.Contains(r["b1"].InvalidReason(true), "hold") {
		t.Errorf("b1 ran while the hold file appeared: %q", r["b1"].InvalidReason(true))
	}
	if !r["b2"].Unrun {
		t.Error("b2 was never started")
	}
	if _, err := ParseCollect("@@STATUS\nrc=0\n"); err == nil {
		t.Error("cut-short output must be an error")
	}
	if _, err := ParseProbe("garbage"); err == nil {
		t.Error("garbage probe")
	}
}

func TestEngineFinishesTaskAndReruns(t *testing.T) {
	cfg := testCfg(t)
	cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
	must(t, os.WriteFile(cfg.JobsFile, []byte("jobs:\n - {id: j, set: main, arm: none, ids: [a1, a2]}\n"), 0o644))
	tr := &fakeTr{}
	e := newEngine(t, cfg, tr, "2026-12-08 23:00")
	_, _ = e.Tick(context.Background())
	tk := e.ownTask("m1", "c1")
	if tk == nil {
		t.Fatal("not started")
	}
	// the batch finished: a1 valid, a2 invalid -> a rerun starts right away on the same cluster
	out := strings.NewReplacer("a1,a2", "a1,a2").Replace(collectOut)
	tr.collect = map[string]string{tk.Batch: out}
	launchedBefore := len(tr.launched)
	_, _ = e.Tick(context.Background())
	if tk.Attempt != 2 || tk.Status != TaskRunning || tk.Machine != "m1" {
		t.Fatalf("rerun on the same machine expected: attempt %d status %s machine %s", tk.Attempt, tk.Status, tk.Machine)
	}
	if len(tr.launched) != launchedBefore+1 || tr.launched[len(tr.launched)-1] != "m1" {
		t.Errorf("rerun launch: %v", tr.launched)
	}
	if !reflect.DeepEqual(tk.Cur, []string{"a2"}) || tk.Scenarios["a1"].Status != ScOK || tk.Scenarios["a1"].TokensIn != 15 {
		t.Errorf("cur %v a1 %+v", tk.Cur, tk.Scenarios["a1"])
	}
	if tk.Scenarios["a1"].Window != "night" {
		t.Errorf("a1 ran 23:00-23:02 JST: %s", tk.Scenarios["a1"].Window)
	}
	rep := BuildReport(e.st)
	if rep.Jobs["j"].Scenarios != 1 || rep.Jobs["j"].TokensIn != 15 || rep.Windows["night"].Scenarios != 1 {
		t.Errorf("report %+v", rep.Jobs["j"])
	}
}

func TestStopPausesWithoutKillingAndResumes(t *testing.T) {
	cfg := testCfg(t)
	cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
	must(t, os.WriteFile(cfg.JobsFile, []byte("jobs:\n - {id: j, set: main, arm: none, ids: [a1, a2]}\n"), 0o644))
	tr := &fakeTr{}
	e := newEngine(t, cfg, tr, "2026-12-08 23:00")
	_, _ = e.Tick(context.Background())
	tk := e.ownTask("m1", "c1")
	must(t, os.MkdirAll(cfg.StateDir, 0o755))
	must(t, os.WriteFile(filepath.Join(cfg.StateDir, "STOP"), nil, 0o644))
	done, _ := e.Tick(context.Background())
	if done {
		t.Fatal("must wait for the running batch")
	}
	if !e.stopMk[tk.ID] {
		t.Error("batch not told to stop")
	}
	// the batch ended after its chunk with a2 never started
	tr.collect = map[string]string{tk.Batch: "@@STATUS\nrc=0\nalive=0\n@@CHUNKS\nc001 rc=0 hold=0 ids=a1\n@@OUTAGE\n@@UNRUN\na2\n@@RESULTS\n{\"results\":[{\"id\":\"a1\",\"started\":\"2026-12-08T23:00:00+09:00\",\"duration_s\":30}]}\n@@END\n"}
	done, _ = e.Tick(context.Background())
	if !done {
		t.Error("controller should exit once nothing is running")
	}
	if tk.Status != TaskPending || tk.Scenarios["a2"].Attempts != 0 || tk.Machine != "m1" {
		t.Errorf("paused task: %s %+v", tk.Status, tk.Scenarios["a2"])
	}
	// a restart picks the task up again, on its pinned machine
	_ = os.Remove(filepath.Join(cfg.StateDir, "STOP"))
	_, _ = e.Tick(context.Background())
	if n := e.ownTask("m1", "c1"); n != tk || !reflect.DeepEqual(tk.Cur, []string{"a2"}) {
		t.Errorf("resume: %+v", tk.Cur)
	}
}

func TestExamJobStartsOnceThroughEngine(t *testing.T) {
	cfg := testCfg(t)
	cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
	must(t, os.WriteFile(cfg.JobsFile, []byte("jobs:\n - {id: plain, set: exam, arm: none}\n - {id: e1, set: exam, arm: none, exam: true}\n - {id: e2, set: exam, arm: none, exam: true, priority: 5}\n"), 0o644))
	tr := &fakeTr{}
	e := newEngine(t, cfg, tr, "2026-12-08 23:00")
	_, _ = e.Tick(context.Background())
	if e.st.Jobs["plain"].Refuse == "" {
		t.Error("blind set without exam: true must be refused")
	}
	if tk := e.ownTask("m1", "c1"); tk == nil || tk.Job != "e1" {
		t.Fatalf("e1 should run: %+v", tk)
	}
	if e.ledger.Find("exam") == nil || e.ledger.Find("exam").Job != "e1" {
		t.Error("ledger not written at start")
	}
	// a later restart (fresh engine, same state dir): e2 is refused, e1 stays valid
	e2 := newEngine(t, cfg, &fakeTr{}, "2026-12-08 23:30")
	_, _ = e2.Tick(context.Background())
	if e2.st.Jobs["e2"].Refuse == "" || e2.st.Jobs["e1"].Refuse != "" {
		t.Errorf("e1 %q e2 %q", e2.st.Jobs["e1"].Refuse, e2.st.Jobs["e2"].Refuse)
	}
}

func TestConfigDefaultsAndValidation(t *testing.T) {
	p := filepath.Join(t.TempDir(), "q.yaml")
	must(t, os.WriteFile(p, []byte("machines:\n - {label: a, repo: ~/r, clusters: [{name: c, work_dir: ~/w}]}\n"), 0o644))
	c, err := LoadConfig(p)
	if err != nil {
		t.Skip(err) // no tz database
	}
	if c.Night.Start != "22:00" || c.Night.End != "08:00" || c.Night.TZ != "Asia/Tokyo" || c.QuietProbes != 3 || c.Machines[0].Shell != "bash -s" {
		t.Errorf("%+v", c.Night)
	}
	must(t, os.WriteFile(p, []byte("machines:\n - {label: a, repo: ~/r, clusters: [{name: c, work_dir: ~/w}]}\n - {label: a, repo: ~/r, clusters: [{name: c, work_dir: ~/w}]}\n"), 0o644))
	if _, err := LoadConfig(p); err == nil {
		t.Error("duplicate machine label")
	}
}

func TestJobsFileArmNone(t *testing.T) {
	p := filepath.Join(t.TempDir(), "jobs.yaml")
	must(t, os.WriteFile(p, []byte("jobs:\n - {id: a, set: main, arm: none}\n - {id: b, set: main, arm: {backend: openai, model: m, key: k}, repeat: 3, window: night}\n"), 0o644))
	jobs, err := LoadJobs(p)
	if err != nil {
		t.Fatal(err)
	}
	if !jobs[0].Arm.None || jobs[1].Arm.Label() != "m" || jobs[1].Repeat != 3 || jobs[1].Unit != "b" || jobs[1].MaxReruns != 2 {
		t.Errorf("%+v", jobs)
	}
	must(t, os.WriteFile(p, []byte("jobs:\n - {id: a, set: main, arm: weird}\n"), 0o644))
	if _, err := LoadJobs(p); err == nil {
		t.Error("arm scalar other than none")
	}
}

func TestShardsSpreadButRepeatsStayPinned(t *testing.T) {
	cfg := testCfg(t)
	cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
	must(t, os.WriteFile(cfg.JobsFile, []byte("jobs:\n - {id: j, set: main, arm: none, shards: 2}\n - {id: n, set: main, arm: none, shards: 2, unit: j, repeat: 2, priority: 2, depends_on: [j]}\n"), 0o644))
	e := newEngine(t, cfg, &fakeTr{}, "2026-12-08 23:00")
	_, _ = e.Tick(context.Background())
	a, b := e.ownTask("m1", "c1"), e.ownTask("m2", "c1")
	if a == nil || b == nil || a.Shard == b.Shard {
		t.Fatalf("two shards of one pass should run on two machines: %+v %+v", a, b)
	}
	if e.st.Pins["j#0"] == "" || e.st.Pins["j#0"] == e.st.Pins["j#1"] {
		t.Errorf("pins %v", e.st.Pins)
	}
	// the repeat of shard s only goes to the machine that ran shard s
	for _, tk := range []*Task{a, b} {
		tk.Status = TaskDone
	}
	_, _ = e.Tick(context.Background())
	for _, m := range []string{"m1", "m2"} {
		if tk := e.ownTask(m, "c1"); tk != nil && e.st.Pins[fmt.Sprintf("j#%d", tk.Shard)] != m {
			t.Errorf("task %s of the unit left its machine: %s", tk.ID, m)
		}
	}
}

func TestCheckRef(t *testing.T) {
	for _, ok := range []string{"", "871f174", "d95bcda25868ef", "v1.2.3"} {
		if err := checkRef(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"main", "HEAD", "latest", "origin", "abc", "a b c d e f", "x..y12345", "-rf12345"} {
		if err := checkRef(bad); err == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
}

func TestOneRefPerMachine(t *testing.T) {
	cfg := testCfg(t)
	cfg.Machines[0].Clusters = append(cfg.Machines[0].Clusters, Cluster{Name: "c2", WorkDir: "~/w1b", Lanes: 1, NoModelConfig: "~/nm.yaml", GitopsTag: "baseline"})
	cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
	must(t, os.WriteFile(cfg.JobsFile, []byte("jobs:\n - {id: a, set: main, arm: none, ref: aaaaaaa, machines: [m1]}\n - {id: b, set: main, arm: none, ref: bbbbbbb, machines: [m1], priority: 2}\n - {id: c, set: main, arm: none, ref: aaaaaaa, machines: [m1], priority: 3}\n"), 0o644))
	e := newEngine(t, cfg, &fakeTr{}, "2026-12-08 23:00")
	_, _ = e.Tick(context.Background())
	_, _ = e.Tick(context.Background())
	// c1 runs ref a; the second cluster of the same machine must not take ref b, only the same ref (job c)
	if tk := e.ownTask("m1", "c1"); tk == nil || tk.Job != "a" {
		t.Fatalf("c1: %+v", tk)
	}
	if tk := e.ownTask("m1", "c2"); tk == nil || tk.Job != "c" {
		t.Fatalf("c2 should take the same-ref job c, got %+v", tk)
	}
}

func TestArchiveRoundTrip(t *testing.T) {
	src := t.TempDir()
	must(t, os.MkdirAll(filepath.Join(src, "c001", "s1"), 0o755))
	must(t, os.WriteFile(filepath.Join(src, "c001", "s1", "incidents.json"), []byte(`[{"x":1}]`), 0o644))
	tgz, err := tarGz2(src)
	if err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	if err := ExtractArchive("@@ARCHIVE\n"+tgz+"\n@@END\n", dst); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "c001", "s1", "incidents.json")); err != nil || string(b) != `[{"x":1}]` {
		t.Errorf("%q %v", b, err)
	}
	if err := ExtractArchive("nothing", dst); err == nil {
		t.Error("no archive must be an error")
	}
}

// tarGz2: like the remote `tar | base64`, for the round-trip test (uses the system tar).
func tarGz2(dir string) (string, error) {
	c := exec.Command("sh", "-c", "tar -czf - -C "+dir+" . | base64")
	b, err := c.Output()
	return string(b), err
}

func TestAddKeepsArmNone(t *testing.T) {
	cfg := testCfg(t)
	cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
	must(t, os.WriteFile(cfg.JobsFile, []byte("jobs:\n - {id: a, set: main, arm: none}\n"), 0o644))
	add := filepath.Join(t.TempDir(), "add.yaml")
	must(t, os.WriteFile(add, []byte("jobs:\n - {id: b, set: main, arm: none}\n"), 0o644))
	cmdAdd(cfg, []string{add})
	jobs, err := LoadJobs(cfg.JobsFile)
	if err != nil || len(jobs) != 2 || !jobs[0].Arm.None || !jobs[1].Arm.None {
		t.Fatalf("%v %+v", err, jobs)
	}
}

func TestPrunePRMeta(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	g := t.TempDir()
	run := func(args ...string) {
		c := exec.Command("git", append([]string{"-C", g}, args...)...)
		c.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	run("init", "-q", "-b", "main")
	run("commit", "-q", "--allow-empty", "-m", "x")
	run("branch", "remedy/live-one")
	d := filepath.Join(g, ".git", "remedy-prs", "remedy")
	must(t, os.MkdirAll(d, 0o755))
	must(t, os.WriteFile(filepath.Join(d, "live-one.json"), []byte("{\n  \"branch\": \"remedy/live-one\",\n  \"title\": \"t\"\n}\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(d, "gone-two.json"), []byte("{\n  \"branch\": \"remedy/gone-two\",\n  \"title\": \"t\"\n}\n"), 0o644))
	out := filepath.Join(t.TempDir(), "removed.txt")
	c := exec.Command(bash, "-c", script("common.sh")+"\nprune_pr_meta "+shq(g)+" "+shq(out))
	if b, err := c.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, b)
	}
	if _, err := os.Stat(filepath.Join(d, "live-one.json")); err != nil {
		t.Error("metadata of an existing branch must stay")
	}
	if _, err := os.Stat(filepath.Join(d, "gone-two.json")); err == nil {
		t.Error("metadata of a missing branch must go")
	}
	if b, _ := os.ReadFile(out); !strings.HasPrefix(string(b), "before=2 after=1 removed=1\n") || !strings.Contains(string(b), "gone-two.json branch=remedy/gone-two") {
		t.Errorf("removal list: %q", b)
	}
}

func TestJobPinnedToCluster(t *testing.T) {
	cfg := testCfg(t)
	cfg.Machines[0].Clusters = append(cfg.Machines[0].Clusters, Cluster{Name: "c2", WorkDir: "~/w1b", Lanes: 1, NoModelConfig: "~/nm.yaml", GitopsTag: "baseline"})
	cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
	must(t, os.WriteFile(cfg.JobsFile, []byte("jobs:\n - {id: p, set: main, arm: none, clusters: [m1/c2]}\n"), 0o644))
	e := newEngine(t, cfg, &fakeTr{}, "2026-12-08 23:00")
	_, _ = e.Tick(context.Background())
	if tk := e.ownTask("m1", "c2"); tk == nil || e.ownTask("m1", "c1") != nil || e.ownTask("m2", "c1") != nil {
		t.Fatal("the job must run on m1/c2 and nowhere else")
	}
}

func TestStopNoWaitLeavesBatchesAlone(t *testing.T) {
	cfg := testCfg(t)
	cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
	must(t, os.WriteFile(cfg.JobsFile, []byte("jobs:\n - {id: j, set: main, arm: none, ids: [a1, a2]}\n"), 0o644))
	tr := &fakeTr{}
	e := newEngine(t, cfg, tr, "2026-12-08 23:00")
	_, _ = e.Tick(context.Background())
	tk := e.ownTask("m1", "c1")
	must(t, os.MkdirAll(cfg.StateDir, 0o755))
	must(t, os.WriteFile(filepath.Join(cfg.StateDir, "STOP-NOWAIT"), nil, 0o644))
	before := len(tr.scripts)
	done, _ := e.Tick(context.Background())
	if !done {
		t.Fatal("-no-wait exits at once")
	}
	for _, s := range tr.scripts[before:] {
		if strings.Contains(s, "/stop") {
			t.Fatalf("-no-wait wrote a stop marker: %s", s)
		}
	}
	if e.stopMk[tk.ID] || tk.Status != TaskRunning {
		t.Errorf("the batch must be left running: %v %s", e.stopMk, tk.Status)
	}
}

func TestSyncRefreshesPinsOfUnstartedJobs(t *testing.T) {
	cfg := testCfg(t)
	st := NewState()
	led, _ := LoadLedger(cfg.StateDir)
	scen := func(string) ([]ScItem, error) { return []ScItem{{"a1", "ca", false}}, nil }
	st.Sync(cfg, []Job{job("p", "main", nil)}, led, scen)
	st.Sync(cfg, []Job{job("p", "main", func(j *Job) { j.Clusters = []string{"m1/c1"} })}, led, scen)
	if got := st.Jobs["p"].Job.Clusters; len(got) != 1 {
		t.Fatalf("unstarted job should pick up the pin: %v", got)
	}
	st.Jobs["p"].Tasks[0].Attempt = 1
	st.Sync(cfg, []Job{job("p", "main", func(j *Job) { j.Clusters = []string{"m2/c1"} })}, led, scen)
	if got := st.Jobs["p"].Job.Clusters; got[0] != "m1/c1" {
		t.Errorf("a started job keeps its placement: %v", got)
	}
}

func TestSyncRefreshesLanesForNextBatches(t *testing.T) {
	cfg := testCfg(t)
	st := NewState()
	led, _ := LoadLedger(cfg.StateDir)
	scen := func(string) ([]ScItem, error) { return []ScItem{{"a1", "ca", false}}, nil }
	st.Sync(cfg, []Job{job("p", "main", nil)}, led, scen)
	st.Jobs["p"].Tasks[0].Attempt = 1 // started
	st.Sync(cfg, []Job{job("p", "main", func(j *Job) { j.Lanes = 2 })}, led, scen)
	if st.Jobs["p"].Job.Lanes != 2 {
		t.Errorf("lanes %d", st.Jobs["p"].Job.Lanes)
	}
}

func TestLanesFallBackToOneBelowTheGuard(t *testing.T) {
	cfg := testCfg(t)
	e := newEngine(t, cfg, &fakeTr{}, "2026-12-08 23:00")
	m, cl := &cfg.Machines[0], &cfg.Machines[0].Clusters[0] // cluster has 2 lanes
	m.Guard.Lane2FreeMemMB = 9000
	j := job("p", "main", func(j *Job) { j.Lanes = 2 })
	if got := e.lanesFor(j, m, cl, &MachineState{FreeMB: 9500}); got != 2 {
		t.Errorf("enough memory: %d", got)
	}
	if got := e.lanesFor(j, m, cl, &MachineState{FreeMB: 8000}); got != 1 {
		t.Errorf("below the guard the task runs on 1 lane (it is not refused): %d", got)
	}
	if got := e.lanesFor(job("q", "main", func(j *Job) { j.Lanes = 5 }), m, cl, &MachineState{FreeMB: 99999}); got != 2 {
		t.Errorf("never more than the cluster has: %d", got)
	}
}

func TestSharedRefsLetClustersRunDifferentRefs(t *testing.T) {
	for _, shared := range []bool{false, true} {
		cfg := testCfg(t)
		cfg.Machines[0].SharedRefs = shared
		cfg.Machines[0].Clusters = append(cfg.Machines[0].Clusters, Cluster{Name: "c2", WorkDir: "~/w1b", Lanes: 1, NoModelConfig: "~/nm.yaml", GitopsTag: "baseline"})
		cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
		must(t, os.WriteFile(cfg.JobsFile, []byte("jobs:\n - {id: a, set: main, arm: none, ref: aaaaaaa, machines: [m1]}\n - {id: b, set: main, arm: none, ref: bbbbbbb, machines: [m1], priority: 2}\n"), 0o644))
		e := newEngine(t, cfg, &fakeTr{}, "2026-12-08 23:00")
		_, _ = e.Tick(context.Background())
		_, _ = e.Tick(context.Background())
		second := e.ownTask("m1", "c2") != nil
		if second != shared {
			t.Errorf("shared_refs=%v: second cluster busy = %v", shared, second)
		}
	}
}

func TestPrunePRMetaWritesCountsEvenWhenNothingIsRemoved(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	g := t.TempDir()
	out := filepath.Join(t.TempDir(), "removed.txt")
	c := exec.Command(bash, "-c", script("common.sh")+"\nprune_pr_meta "+shq(g)+" "+shq(out))
	if b, err := c.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, b)
	}
	if b, _ := os.ReadFile(out); string(b) != "before=0 after=0 removed=0\n" {
		t.Errorf("%q", b)
	}
}

// cancel: the running batch is killed, the finished attempt's invalid scenarios are not rerun, the job is not picked
// again; a disabled job's ended batch is not rerun either.
func TestCancelKillsAndNeverReruns(t *testing.T) {
	cfg := testCfg(t)
	cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
	must(t, os.WriteFile(cfg.JobsFile, []byte("jobs:\n - {id: j, set: main, arm: none, ids: [a1, a2]}\n"), 0o644))
	tr := &fakeTr{}
	e := newEngine(t, cfg, tr, "2026-12-08 23:00")
	_, _ = e.Tick(context.Background())
	tk := e.ownTask("m1", "c1")
	if tk == nil {
		t.Fatal("not started")
	}
	must(t, RequestCancel(cfg.StateDir, "j"))
	tr.collect = map[string]string{tk.Batch: collectOut} // the killed batch ended: a1 valid, a2 invalid
	launched := len(tr.launched)
	_, _ = e.Tick(context.Background())
	killed := false
	for _, s := range tr.scripts {
		if strings.Contains(s, "kill -TERM") && strings.Contains(s, tk.Batch) {
			killed = true
		}
	}
	if !killed {
		t.Error("no kill script sent for the running batch")
	}
	if len(tr.launched) != launched || tk.Status != TaskIncomplete {
		t.Errorf("cancelled job rerun: launched %d->%d status %s", launched, len(tr.launched), tk.Status)
	}
	if got := e.st.JobStatus("j"); got != "cancelled" {
		t.Errorf("status %s", got)
	}
	if _, err := os.Stat(filepath.Join(cfg.StateDir, "cancel", "j")); !os.IsNotExist(err) {
		t.Error("handled cancel request left behind")
	}

	// disabled (jobs file) while its batch runs: the ended batch is not rerun
	cfg2 := testCfg(t)
	cfg2.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
	must(t, os.WriteFile(cfg2.JobsFile, []byte("jobs:\n - {id: k, set: main, arm: none, ids: [a1, a2]}\n"), 0o644))
	tr2 := &fakeTr{}
	e2 := newEngine(t, cfg2, tr2, "2026-12-08 23:00")
	_, _ = e2.Tick(context.Background())
	tk2 := e2.ownTask("m1", "c1")
	must(t, os.WriteFile(cfg2.JobsFile, []byte("jobs:\n - {id: k, set: main, arm: none, ids: [a1, a2], disabled: true}\n"), 0o644))
	tr2.collect = map[string]string{tk2.Batch: collectOut}
	n := len(tr2.launched)
	_, _ = e2.Tick(context.Background())
	if len(tr2.launched) != n || tk2.Status != TaskIncomplete {
		t.Errorf("disabled job rerun: launched %d->%d status %s", n, len(tr2.launched), tk2.Status)
	}
}

// batch.sh hands every scenario to one run when the ref's runner honors the stop file.
func TestBatchScriptOneRunForLaneDispatch(t *testing.T) {
	b := script("batch.sh")
	for _, want := range []string{"grep -q ZOO_STOP_FILE", "ZQ_CHUNK=$#", "ZOO_UNRUN_FILE=$B/unrun.txt", "sync_cluster", "remedy.zoo.nomodel.yaml",
		"grep -q ZOO_FEED_FILE", "ZOO_FEED_FILE=$B/feed ZOO_IDLE_FILE=$B/idle", "ZOO_FEED_IDLE_TIMEOUT=${ZQ_FEED_IDLE_S:-180}s", "$B/holds.txt"} {
		if !strings.Contains(b, want) {
			t.Errorf("batch.sh lacks %q", want)
		}
	}
}

// 2026-12-12: an unhealthy cluster says why (health_why) and, with auto_reset, an idle one is reset by the queue itself.
func TestUnhealthyReasonAndAutoReset(t *testing.T) {
	p, err := ParseProbe("hold=0\nfree_mb=8000\nload=0.5\nrunners=0\nlocks=0\nunhealthy=1\nwhy=ErrorBudgetBurn order-freshness storefront-zoob | NetworkPolicy web-egress 22h\n")
	must(t, err)
	free, why := Judge(p, Guard{}, false)
	if free || !strings.Contains(why, "cluster unhealthy: ErrorBudgetBurn order-freshness") {
		t.Fatalf("the reason of an unhealthy cluster is lost: %v %q", free, why)
	}
	cfg := testCfg(t)
	cfg.AutoReset = AutoReset{UnhealthyProbes: 3}
	cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
	must(t, os.WriteFile(cfg.JobsFile, []byte("jobs: []\n"), 0o644))
	bad := "hold=0\nfree_mb=8000\nload=0.5\nrunners=0\nlocks=0\nunhealthy=1\nwhy=stuck worker\n"
	tr := &fakeTr{probe: map[string]string{"m1": bad}}
	e := newEngine(t, cfg, tr, "2026-12-12 14:00")
	resets := func() int {
		n := 0
		for _, s := range tr.scripts {
			if strings.Contains(s, "zoo.sh start") {
				n++
			}
		}
		return n
	}
	for i := 1; i <= 2; i++ {
		_, _ = e.Tick(context.Background())
		if resets() != 0 {
			t.Fatalf("reset after %d unhealthy probes, want 3", i)
		}
	}
	_, _ = e.Tick(context.Background())
	if resets() == 0 {
		t.Fatal("no reset after 3 unhealthy probes of an idle cluster")
	}
	n := resets()
	for i := 0; i < 4; i++ { // still unhealthy after the reset: no reset loop within min_interval
		_, _ = e.Tick(context.Background())
	}
	if resets() != n {
		t.Fatalf("reset again within min_interval: %d -> %d", n, resets())
	}
	// a cluster with a runner on it is never reset, and auto_reset off does nothing
	cfg2 := testCfg(t)
	cfg2.JobsFile = cfg.JobsFile
	tr2 := &fakeTr{probe: map[string]string{"m1": bad}}
	e2 := newEngine(t, cfg2, tr2, "2026-12-12 14:00")
	for i := 0; i < 5; i++ {
		_, _ = e2.Tick(context.Background())
	}
	for _, s := range tr2.scripts {
		if strings.Contains(s, "zoo.sh start") {
			t.Fatal("auto_reset is off but a reset was started")
		}
	}
	busy := "hold=0\nfree_mb=8000\nload=0.5\nrunners=1\nlocks=0\nunhealthy=1\n"
	tr3 := &fakeTr{probe: map[string]string{"m1": busy}}
	e3 := newEngine(t, cfg, tr3, "2026-12-12 14:00")
	for i := 0; i < 5; i++ {
		_, _ = e3.Tick(context.Background())
	}
	for _, s := range tr3.scripts {
		if strings.Contains(s, "zoo.sh start") {
			t.Fatal("a cluster with a runner on it was reset")
		}
	}
}

func TestPreflightStrayLockAndBadRules(t *testing.T) {
	base := "hold=0\nfree_mb=8000\nload=0.5\nrunners=0\nlocks=0\nother_runner=0\n"
	for _, c := range []struct{ extra, want string }{
		{"stray=4098399\nbad_rules=\n", "stray port-forward holds the zoo lock (pid 4098399)"},
		{"stray=\nbad_rules=monitoring/consumer-lag\n", "stale resourceVersion (monitoring/consumer-lag)"},
	} {
		p, err := ParseProbe(base + c.extra)
		must(t, err)
		if free, why := Judge(p, Guard{}, false); free || !strings.Contains(why, c.want) {
			t.Fatalf("%q: %v %q", c.extra, free, why)
		}
	}
	p, _ := ParseProbe(base + "stray=\nbad_rules=\n")
	if free, _ := Judge(p, Guard{}, false); !free {
		t.Fatal("an empty stray / bad_rules must not block a free cluster")
	}
	// an idle cluster with a finding is healed at once; one with a runner on it is left alone
	cfg := testCfg(t)
	cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
	must(t, os.WriteFile(cfg.JobsFile, []byte("jobs: []\n"), 0o644))
	tr := &fakeTr{probe: map[string]string{"m1": base + "stray=4098399\nbad_rules=\n"}}
	e := newEngine(t, cfg, tr, "2026-12-12 14:00")
	_, _ = e.Tick(context.Background())
	healed := 0
	for _, s := range tr.scripts {
		if strings.Contains(s, "heal_cluster") {
			healed++
		}
	}
	if healed == 0 {
		t.Fatal("an idle cluster with a stray lock holder was not healed")
	}
	busy := strings.Replace(base, "runners=0", "runners=1", 1) + "stray=4098399\n"
	tr2 := &fakeTr{probe: map[string]string{"m1": busy}}
	e2 := newEngine(t, cfg, tr2, "2026-12-12 14:00")
	_, _ = e2.Tick(context.Background())
	for _, s := range tr2.scripts {
		if strings.Contains(s, "heal_cluster") {
			t.Fatal("a cluster with a runner on it was healed")
		}
	}
	if !strings.Contains(ResetScript(&Machine{Repo: "r"}, &Cluster{WorkDir: "w"}, ""), "heal_cluster") {
		t.Fatal("a reset must heal first (a stray lock holder would block the reset itself)")
	}
}

// A running task whose batch the controller could not read for a while must not be shown as if its numbers were
// current (2026-12-13: a status said 10/12 for half an hour while the batches had finished; the machine was unreachable).
func TestStatusMarksStaleRunningTask(t *testing.T) {
	cfg := testCfg(t)
	cfg.PollSeconds = 60
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	mk := func(polled time.Time) string {
		st := NewState()
		task := &Task{ID: "j#1#0", Job: "j", Status: TaskRunning, Machine: "m1", Cluster: "c1", Order: []string{"a1", "a2"},
			Scenarios: map[string]*ScState{"a1": {Status: ScOK}, "a2": {Status: ScPending}}, Polled: polled}
		st.Jobs["j"] = &JobState{Job: Job{ID: "j", Lanes: 1}, Tasks: []*Task{task}}
		st.Machines["m1/c1"] = &MachineState{Task: "j#1#0", At: now, Reason: "running queue task"}
		var b strings.Builder
		WriteStatus(&b, cfg, st, true, now)
		return b.String()
	}
	if out := mk(now.Add(-30 * time.Second)); strings.Contains(out, "STALE") {
		t.Fatalf("a task read 30 s ago is fresh:\n%s", out)
	}
	out := mk(now.Add(-40 * time.Minute))
	if !strings.Contains(out, "STALE") || !strings.Contains(out, "running?") || !strings.Contains(out, "!! 1 running task(s) are STALE") {
		t.Fatalf("a task not read for 40 min must be marked stale in its row and in the footer:\n%s", out)
	}
	if strings.Contains(mk(time.Time{}), "STALE") {
		t.Fatal("a task with no recorded read yet (state written by an older controller) is not marked")
	}
}
