package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// metricsTr: fakeTr with machines that cannot be reached and a reset that starts.
type metricsTr struct {
	fakeTr
	down map[string]bool // machine label -> unreachable
}

func (f *metricsTr) Run(ctx context.Context, m *Machine, s string) (string, error) {
	if f.down[m.Label] {
		return "", errors.New(m.Label + ": ssh: connect to host secret-host.example port 22: timed out")
	}
	if strings.Contains(s, "zoo.sh start") {
		f.scripts = append(f.scripts, s)
		return "reset started: /srv/zqsentinel/w/queue/reset.log\n", nil
	}
	return f.fakeTr.Run(ctx, m, s)
}

func render(t *testing.T, e *Engine, now time.Time) string {
	t.Helper()
	var b bytes.Buffer
	must(t, RenderMetrics(&b, e.snapshot(), now, time.Time{}))
	return b.String()
}

var (
	sampleRE  = regexp.MustCompile(`^([a-z_]+)(\{([a-z_]+="(?:[^"\\]|\\.)*")(,[a-z_]+="(?:[^"\\]|\\.)*")*\})? (\S+)$`)
	labelName = regexp.MustCompile(`([a-z_]+)="`)
)

// checkFormat: every line is a HELP / TYPE header or a sample of the family announced last; label names are the
// documented ones; a family is announced once.
func checkFormat(t *testing.T, out string) {
	t.Helper()
	allowed := map[string]bool{"machine": true, "cluster": true, "state": true, "kind": true, "trigger": true, "result": true,
		"code": true, "job": true, "task": true, "status": true, "le": true, "class": true}
	seen := map[string]bool{}
	fam, typ := "", ""
	for _, l := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
		switch {
		case strings.HasPrefix(l, "# HELP "):
			fam = strings.Fields(l)[2]
			if seen[fam] {
				t.Errorf("family %s announced twice", fam)
			}
			seen[fam] = true
			if !strings.HasPrefix(fam, "zoo_queue_") {
				t.Errorf("family %s lacks the zoo_queue_ prefix", fam)
			}
		case strings.HasPrefix(l, "# TYPE "):
			f := strings.Fields(l)
			if f[2] != fam || (f[3] != "gauge" && f[3] != "counter" && f[3] != "histogram") {
				t.Errorf("bad TYPE line %q", l)
			}
			typ = f[3]
		default:
			m := sampleRE.FindStringSubmatch(l)
			if m == nil {
				t.Errorf("not a sample line: %q", l)
				continue
			}
			name := m[1]
			if typ == "histogram" {
				name = strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(name, "_bucket"), "_sum"), "_count")
			}
			if name != fam {
				t.Errorf("sample %q outside its family (%s)", l, fam)
			}
			for _, ln := range labelName.FindAllStringSubmatch(m[2], -1) {
				if !allowed[ln[1]] {
					t.Errorf("label %s not documented: %q", ln[1], l)
				}
			}
		}
	}
}

func value(t *testing.T, out, series string) string {
	t.Helper()
	for _, l := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(l, series+" "); ok {
			return v
		}
	}
	return ""
}

// one cluster state is 1, the others 0
func stateOf(t *testing.T, out, machine, cluster string) string {
	t.Helper()
	on := ""
	for _, s := range clusterStates {
		v := value(t, out, `zoo_queue_cluster_state{machine="`+machine+`",cluster="`+cluster+`",state="`+s+`"}`)
		switch v {
		case "1":
			if on != "" {
				t.Errorf("%s/%s: two states on (%s, %s)", machine, cluster, on, s)
			}
			on = s
		case "0":
		default:
			t.Errorf("%s/%s state %s: value %q", machine, cluster, s, v)
		}
	}
	return on
}

func TestMetricsProbeStatesAndMachines(t *testing.T) {
	cfg := testCfg(t)
	cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml") // no jobs: nothing is dispatched
	tr := &metricsTr{down: map[string]bool{"m2": true}}
	tr.probe = map[string]string{"m1": "hold=0\nfree_mb=8000\nload=0.75\nrunners=0\nlocks=0\n"}
	e := newEngine(t, cfg, tr, "2026-12-08 23:00")
	out := render(t, e, tm("2026-12-08 23:00"))
	if got := stateOf(t, out, "m1", "c1"); got != "unknown" {
		t.Errorf("before any probe: %s", got)
	}
	_, err := e.Tick(context.Background())
	must(t, err)
	out = render(t, e, tm("2026-12-08 23:00"))
	checkFormat(t, out)
	if got := stateOf(t, out, "m1", "c1"); got != StFree {
		t.Errorf("m1/c1 %s, want free (quiet_probes 1)", got)
	}
	if got := stateOf(t, out, "m2", "c1"); got != StUnreachable {
		t.Errorf("m2/c1 %s, want unreachable", got)
	}
	for series, want := range map[string]string{
		`zoo_queue_up`: "1",
		`zoo_queue_cluster_free{machine="m1",cluster="c1"}`:                            "1",
		`zoo_queue_cluster_free{machine="m2",cluster="c1"}`:                            "0",
		`zoo_queue_machine_free_memory_bytes{machine="m1"}`:                            "8388608000",
		`zoo_queue_machine_load{machine="m1"}`:                                         "0.75",
		`zoo_queue_machine_free_memory_bytes{machine="m2"}`:                            "", // never answered: no value at all
		`zoo_queue_cluster_probe_success_timestamp_seconds{machine="m2",cluster="c1"}`: "",
		`zoo_queue_cluster_probe_timestamp_seconds{machine="m2",cluster="c1"}`:         fmtFloat(unix(tm("2026-12-08 23:00"))),
		`zoo_queue_tick_last_duration_seconds{kind="full"}`:                            "0",
		`zoo_queue_tick_duration_seconds_count{kind="full"}`:                           "1",
		`zoo_queue_tick_running_seconds`:                                               "0",
	} {
		if got := value(t, out, series); got != want {
			t.Errorf("%s = %q, want %q", series, got, want)
		}
	}
	if !strings.Contains(out, "zoo_queue_state_updated_timestamp_seconds ") {
		t.Error("no state updated timestamp")
	}

	// a load the probe could not report is left out, not shown as 0
	tr.probe["m1"] = "hold=0\nfree_mb=8000\nrunners=0\nlocks=0\n"
	_, _ = e.Tick(context.Background())
	if out = render(t, e, tm("2026-12-08 23:00")); strings.Contains(out, `zoo_queue_machine_load{machine="m1"}`) {
		t.Error("load shown although the probe had none")
	}
	// memory guard and unhealthy are their own states
	cfg.Machines[0].Guard.MinFreeMemMB = 9000
	_, _ = e.Tick(context.Background())
	if got := stateOf(t, render(t, e, tm("2026-12-08 23:00")), "m1", "c1"); got != StGuard {
		t.Errorf("m1/c1 %s, want guard", got)
	}
	tr.probe["m1"] = "hold=0\nfree_mb=9500\nrunners=0\nlocks=0\nunhealthy=1\nwhy=/srv/zqsentinel/w alert X\n"
	_, _ = e.Tick(context.Background())
	out = render(t, e, tm("2026-12-08 23:00"))
	if got := stateOf(t, out, "m1", "c1"); got != StUnhealthy {
		t.Errorf("m1/c1 %s, want unhealthy", got)
	}
	if v := value(t, out, `zoo_queue_cluster_unhealthy_probes{machine="m1",cluster="c1"}`); v != "1" {
		t.Errorf("unhealthy probes %q", v)
	}
}

func TestMetricsQuietState(t *testing.T) {
	cfg := testCfg(t)
	cfg.QuietProbes = 3
	cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
	e := newEngine(t, cfg, &metricsTr{}, "2026-12-08 23:00")
	_, _ = e.Tick(context.Background())
	if got := stateOf(t, render(t, e, tm("2026-12-08 23:00")), "m1", "c1"); got != "quiet" {
		t.Errorf("free once of three: %s, want quiet", got)
	}
}

// auto reset: counted when it is started, followed while the zoo lock is held, ended by the first idle probe at least
// resetSettle later: success when healthy, failure when still unhealthy; a reset that cannot start is a failure at once.
func TestMetricsResetLifecycle(t *testing.T) {
	cfg := testCfg(t)
	cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
	cfg.AutoReset = AutoReset{UnhealthyProbes: 2, MinIntervalMinutes: 1}
	tr := &metricsTr{}
	unhealthy := "hold=0\nfree_mb=8000\nload=0.5\nrunners=0\nlocks=0\nunhealthy=1\n"
	tr.probe = map[string]string{"m1": unhealthy}
	now := tm("2026-12-08 23:00")
	e := newEngine(t, cfg, tr, "2026-12-08 23:00")
	e.now = func() time.Time { return now }
	tick := func(d time.Duration) string {
		now = now.Add(d)
		_, err := e.Tick(context.Background())
		must(t, err)
		return render(t, e, now)
	}
	tick(0)
	out := tick(time.Minute) // second unhealthy probe: the reset starts
	if got := stateOf(t, out, "m1", "c1"); got != "resetting" {
		t.Fatalf("after the auto reset started: %s", got)
	}
	tr.probe["m1"] = "hold=0\nfree_mb=8000\nload=0.5\nrunners=0\nlocks=1\n" // zoo.sh holds the lock
	out = tick(time.Minute)
	if got := stateOf(t, out, "m1", "c1"); got != "resetting" {
		t.Errorf("while the reset holds the lock: %s", got)
	}
	tr.probe["m1"] = "hold=0\nfree_mb=8000\nload=0.5\nrunners=0\nlocks=0\n"
	out = tick(3 * time.Minute)
	checkFormat(t, out)
	if got := stateOf(t, out, "m1", "c1"); got != StFree {
		t.Errorf("after the reset: %s", got)
	}
	for series, want := range map[string]string{
		`zoo_queue_resets_total{machine="m1",cluster="c1",trigger="auto",result="success"}`: "1",
		`zoo_queue_reset_duration_seconds_count{machine="m1",cluster="c1"}`:                 "1",
		`zoo_queue_reset_duration_seconds_sum{machine="m1",cluster="c1"}`:                   "240",
		`zoo_queue_reset_duration_seconds_bucket{machine="m1",cluster="c1",le="180"}`:       "0",
		`zoo_queue_reset_duration_seconds_bucket{machine="m1",cluster="c1",le="300"}`:       "1",
		`zoo_queue_reset_duration_seconds_bucket{machine="m1",cluster="c1",le="+Inf"}`:      "1",
		`zoo_queue_resets_total{machine="m1",cluster="c1",trigger="auto",result="failure"}`: "",
	} {
		if got := value(t, out, series); got != want {
			t.Errorf("%s = %q, want %q", series, got, want)
		}
	}

	// a reset after which the cluster is still unhealthy failed; an idle probe right after the start does not end it
	tr.probe["m1"] = unhealthy
	tick(time.Minute)
	tick(time.Minute) // started (min interval 1 minute)
	if e.st.Machines["m1/c1"].Reset == nil {
		t.Fatal("second auto reset not started")
	}
	tick(5 * time.Second)
	if e.st.Machines["m1/c1"].Reset == nil {
		t.Error("an idle probe 5 s after the start ended the reset")
	}
	out = tick(time.Minute)
	if v := value(t, out, `zoo_queue_resets_total{machine="m1",cluster="c1",trigger="auto",result="failure"}`); v != "1" {
		t.Errorf("failed reset counted %q", v)
	}
}

func TestMetricsResetThatCannotStart(t *testing.T) {
	cfg := testCfg(t)
	cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
	cfg.AutoReset = AutoReset{UnhealthyProbes: 1}
	tr := &failingResetTr{}
	tr.probe = map[string]string{"m1": "hold=0\nfree_mb=8000\nrunners=0\nlocks=0\nunhealthy=1\n"}
	e := newEngine(t, cfg, tr, "2026-12-08 23:00")
	_, _ = e.Tick(context.Background())
	out := render(t, e, tm("2026-12-08 23:00"))
	if v := value(t, out, `zoo_queue_resets_total{machine="m1",cluster="c1",trigger="auto",result="failure"}`); v != "1" {
		t.Errorf("reset that could not start: %q", v)
	}
	if got := stateOf(t, out, "m1", "c1"); got != StUnhealthy {
		t.Errorf("state %s", got)
	}
}

// zoo-queue reset runs in another process: its note makes the controller follow the reset (trigger manual).
func TestMetricsManualResetNote(t *testing.T) {
	cfg := testCfg(t)
	cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
	tr := &metricsTr{}
	tr.probe = map[string]string{"m1": "hold=0\nfree_mb=8000\nrunners=0\nlocks=1\n"}
	now := tm("2026-12-08 23:00")
	e := newEngine(t, cfg, tr, "2026-12-08 23:00")
	e.now = func() time.Time { return now }
	must(t, noteManualReset(cfg.StateDir, "m1/c1", now))
	_, _ = e.Tick(context.Background())
	if got := stateOf(t, render(t, e, now), "m1", "c1"); got != "resetting" {
		t.Errorf("state %s, want resetting", got)
	}
	if es, _ := os.ReadDir(resetNoteDir(cfg.StateDir)); len(es) != 0 {
		t.Errorf("note not consumed: %v", es)
	}
	tr.probe["m1"] = "hold=0\nfree_mb=8000\nrunners=0\nlocks=0\n"
	now = now.Add(2 * time.Minute)
	_, _ = e.Tick(context.Background())
	if v := value(t, render(t, e, now), `zoo_queue_resets_total{machine="m1",cluster="c1",trigger="manual",result="success"}`); v != "1" {
		t.Errorf("manual reset %q", v)
	}
}

// a running task: running state, polled timestamp, stale after three poll intervals; the batch end is counted by its
// exit code, and the counters come back from state.json after a restart.
func TestMetricsTasksBatchesAndRestart(t *testing.T) {
	cfg := testCfg(t)
	cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
	must(t, os.WriteFile(cfg.JobsFile, []byte("jobs:\n - {id: j, set: main, arm: none, ids: [a1, a2, b1], machines: [m1]}\n"), 0o644))
	tr := &metricsTr{}
	now := tm("2026-12-08 23:00")
	e := newEngine(t, cfg, tr, "2026-12-08 23:00")
	e.now = func() time.Time { return now }
	_, _ = e.Tick(context.Background())
	tk := e.ownTask("m1", "c1")
	if tk == nil {
		t.Fatal("not started")
	}
	_, _ = e.Tick(context.Background()) // polled
	out := render(t, e, now)
	checkFormat(t, out)
	lbl := `{job="j",task="` + tk.ID + `",machine="m1",cluster="c1"}`
	if got := stateOf(t, out, "m1", "c1"); got != "running" {
		t.Errorf("state %s", got)
	}
	if v := value(t, out, "zoo_queue_task_stale"+lbl); v != "0" {
		t.Errorf("fresh task stale=%q", v)
	}
	if v := value(t, out, "zoo_queue_task_polled_timestamp_seconds"+lbl); v != fmtFloat(unix(now)) {
		t.Errorf("polled %q", v)
	}
	if v := value(t, out, `zoo_queue_job_scenarios{job="j",status="remaining"}`); v != "3" {
		t.Errorf("remaining %q", v)
	}
	if v := value(t, out, `zoo_queue_tasks{status="running"}`); v != "1" {
		t.Errorf("running tasks %q", v)
	}
	// the machine cannot be reached: the task goes stale after three minutes (poll 1 s)
	tr.down = map[string]bool{"m1": true}
	now = now.Add(4 * time.Minute)
	_, _ = e.Tick(context.Background())
	out = render(t, e, now)
	if got := stateOf(t, out, "m1", "c1"); got != "stale" {
		t.Errorf("state %s, want stale", got)
	}
	if v := value(t, out, "zoo_queue_task_stale"+lbl); v != "1" {
		t.Errorf("stale=%q", v)
	}
	// it is reachable again and the batch has ended with rc 0
	tr.down = nil
	tr.collect = map[string]string{tk.Batch: collectOut}
	now = now.Add(time.Minute)
	_, _ = e.Tick(context.Background())
	out = render(t, e, now)
	if v := value(t, out, `zoo_queue_batches_total{machine="m1",cluster="c1",code="0"}`); v != "1" {
		t.Errorf("batches %q\n%s", v, out)
	}
	if v := value(t, out, `zoo_queue_job_scenarios{job="j",status="valid"}`); v == "" || v == "0" {
		t.Errorf("valid %q", v)
	}
	// a new controller reads the counters from the state
	e2 := newEngine(t, cfg, tr, "2026-12-08 23:10")
	if v := value(t, render(t, e2, now), `zoo_queue_batches_total{machine="m1",cluster="c1",code="0"}`); v != "1" {
		t.Errorf("after a restart: %q", v)
	}
}

// Nothing about the environment reaches the output: no ssh target, path, key file, model url, probe text, host name
// or working directory.
func TestMetricsCarryNoEnvironment(t *testing.T) {
	cfg := testCfg(t)
	cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
	must(t, os.WriteFile(cfg.JobsFile, []byte(`jobs:
 - {id: j, set: main, ids: [a1], machines: [m1], arm: {backend: openai, url: "http://secret-model.example/v1", model: secret-model-name, key: k}}
`), 0o644))
	cfg.Machines[0].SSH = "secret-user@secret-host.example"
	cfg.Machines[0].Prelude = "export PATH=/opt/secret-prefix/bin:$PATH"
	cfg.Machines[0].Repo = "/srv/zqsentinel/secret-repo"
	cfg.Machines[0].Keys = map[string]Key{"k": {File: "/srv/zqsentinel/secret-key.env", Var: "SECRET_VAR"}}
	cfg.Machines[0].Clusters[0].WorkDir = "/srv/zqsentinel/secret-work"
	cfg.Machines[0].Clusters[0].HealthCmd = "secret-health-cmd"
	cfg.Machines[1].SSH = "192.0.2.77"
	tr := &metricsTr{down: map[string]bool{"m2": true}}
	tr.probe = map[string]string{"m1": "hold=0\nfree_mb=8000\nrunners=0\nlocks=0\nunhealthy=1\nwhy=/srv/zqsentinel/secret-work: alert secret-alert\nstray=4242\n"}
	cfg.AutoReset = AutoReset{UnhealthyProbes: 1}
	e := newEngine(t, cfg, tr, "2026-12-08 23:00")
	_, _ = e.Tick(context.Background())
	tr.probe["m1"] = "hold=0\nfree_mb=8000\nrunners=0\nlocks=0\n"
	_, _ = e.Tick(context.Background())
	out := render(t, e, tm("2026-12-08 23:00"))
	forbidden := []string{"secret", "192.0.2.77", "4242", "/srv", "/opt", "zqsentinel", cfg.StateDir, filepath.Dir(cfg.JobsFile)}
	if wd, err := os.Getwd(); err == nil {
		forbidden = append(forbidden, wd)
	}
	if h, err := os.UserHomeDir(); err == nil && len(h) > 1 {
		forbidden = append(forbidden, h)
	}
	if h, err := os.Hostname(); err == nil && len(h) > 2 {
		forbidden = append(forbidden, h)
	}
	for _, f := range forbidden {
		if strings.Contains(out, f) {
			t.Errorf("output contains %q", f)
		}
	}
	checkFormat(t, out)
}

func TestMetricsLabelEscaping(t *testing.T) {
	s := &Snapshot{Jobs: []JobSnap{{Job: "a\"b\\c\nd", Valid: 1}}, TaskStatus: map[string]int{}}
	var b bytes.Buffer
	must(t, RenderMetrics(&b, s, time.Now(), time.Time{}))
	if !strings.Contains(b.String(), `zoo_queue_job_scenarios{job="a\"b\\c\nd",status="valid"} 1`) {
		t.Errorf("escaping:\n%s", b.String())
	}
	checkFormat(t, b.String())
}

func TestMetricsTickRunning(t *testing.T) {
	var b bytes.Buffer
	now := time.Now()
	must(t, RenderMetrics(&b, &Snapshot{TaskStatus: map[string]int{}}, now, now.Add(-90*time.Second)))
	if v := value(t, b.String(), "zoo_queue_tick_running_seconds"); v != "90" {
		t.Errorf("tick running %q", v)
	}
}

func TestMetricsHTTP(t *testing.T) {
	cfg := testCfg(t)
	cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
	e := newEngine(t, cfg, &metricsTr{}, "2026-12-08 23:00")
	_, _ = e.Tick(context.Background())
	srv := httptest.NewServer(e.met)
	defer srv.Close()
	res, err := http.Get(srv.URL + "/metrics")
	must(t, err)
	var body bytes.Buffer
	_, _ = body.ReadFrom(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/plain; version=0.0.4") {
		t.Errorf("GET /metrics: %d %s", res.StatusCode, res.Header.Get("Content-Type"))
	}
	checkFormat(t, body.String())
	if !strings.Contains(body.String(), `zoo_queue_cluster_state{machine="m1",cluster="c1",state="free"} 1`) {
		t.Errorf("body:\n%s", body.String())
	}
	for _, c := range []struct {
		method, path string
		want         int
	}{{"GET", "/", 404}, {"GET", "/debug/pprof/", 404}, {"POST", "/metrics", 405}} {
		req, _ := http.NewRequest(c.method, srv.URL+c.path, nil)
		res, err := http.DefaultClient.Do(req)
		must(t, err)
		res.Body.Close()
		if res.StatusCode != c.want {
			t.Errorf("%s %s: %d, want %d", c.method, c.path, res.StatusCode, c.want)
		}
	}
}

// off by default: no metrics address, nothing listens; a bad address is refused by the config check.
func TestMetricsOffAndConfig(t *testing.T) {
	stop, err := serveMetrics("", newEngineMetrics())
	if stop != nil || err != nil {
		t.Errorf("metrics off: stop=%v err=%v", stop != nil, err)
	}
	dir := t.TempDir()
	base := "machines:\n - {label: m1, repo: r, clusters: [{name: c1, work_dir: w}]}\n"
	p := filepath.Join(dir, "q.yaml")
	must(t, os.WriteFile(p, []byte(base), 0o644))
	c, err := LoadConfig(p)
	must(t, err)
	if c.Metrics != "" {
		t.Errorf("default metrics %q", c.Metrics)
	}
	must(t, os.WriteFile(p, []byte(base+"metrics: 127.0.0.1:9469\n"), 0o644))
	if c, err = LoadConfig(p); err != nil || c.Metrics != "127.0.0.1:9469" {
		t.Errorf("metrics: %v %q", err, c.Metrics)
	}
	must(t, os.WriteFile(p, []byte(base+"metrics: 9469\n"), 0o644))
	if _, err := LoadConfig(p); err == nil {
		t.Error("metrics: 9469 (no host:port) accepted")
	}
	// on: it listens (loopback, a free port) and stops
	stop, err = serveMetrics("127.0.0.1:0", newEngineMetrics())
	must(t, err)
	stop()
}

// Pending tasks of cancelled and disabled jobs are not pending work: they get their own status values.
func TestMetricsTasksOfCancelledAndDisabledJobs(t *testing.T) {
	cfg := testCfg(t)
	cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
	must(t, os.WriteFile(cfg.JobsFile, []byte("jobs:\n - {id: live, set: main, arm: none, ids: [a1], machines: [m1]}\n - {id: gone, set: main, arm: none, ids: [a2], machines: [m1]}\n - {id: off, set: main, arm: none, ids: [b1], machines: [m1], disabled: true}\n - {id: both, set: main, arm: none, ids: [b2], machines: [m1], disabled: true}\n"), 0o644))
	now := tm("2026-12-08 23:00")
	e := newEngine(t, cfg, &metricsTr{}, "2026-12-08 23:00")
	e.now = func() time.Time { return now }
	_, _ = e.Tick(context.Background()) // loads the jobs; "live" starts and runs
	e.st.Jobs["gone"].Cancel = true
	e.st.Jobs["both"].Cancel = true
	out := render(t, e, now)
	checkFormat(t, out)
	for st, want := range map[string]string{"pending": "0", "cancelled": "2", "disabled": "1", "running": "1"} {
		if v := value(t, out, `zoo_queue_tasks{status="`+st+`"}`); v != want {
			t.Errorf("status %s = %q, want %s", st, v, want)
		}
	}
}
