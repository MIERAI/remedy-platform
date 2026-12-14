package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The metrics a watcher outside the controller needs to replay the auto reset decision and to tell the troubles of an
// idle cluster apart (2026-12-14).

// zoo_queue_cluster_unhealthy_probes is zeroed by the probe that starts an auto reset, so a scrape never sees the count
// the decision was taken on; zoo_queue_cluster_unhealthy_run_probes keeps it until the next probe.
func TestMetricsUnhealthyRunSurvivesTheAutoReset(t *testing.T) {
	cfg := testCfg(t)
	cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
	cfg.AutoReset = AutoReset{UnhealthyProbes: 3, MinIntervalMinutes: 120}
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
		out := render(t, e, now)
		checkFormat(t, out)
		return out
	}
	run := `zoo_queue_cluster_unhealthy_run_probes{machine="m1",cluster="c1"}`
	cnt := `zoo_queue_cluster_unhealthy_probes{machine="m1",cluster="c1"}`
	at := `zoo_queue_cluster_auto_reset_timestamp_seconds{machine="m1",cluster="c1"}`
	out := tick(0)
	if value(t, out, run) != "1" || value(t, out, cnt) != "1" || value(t, out, at) != "" {
		t.Fatalf("first unhealthy probe: run %q count %q reset at %q", value(t, out, run), value(t, out, cnt), value(t, out, at))
	}
	tick(time.Minute)
	out = tick(time.Minute) // third: the auto reset starts
	if got := stateOf(t, out, "m1", "c1"); got != "resetting" {
		t.Fatalf("after the third unhealthy probe: %s", got)
	}
	if v := value(t, out, cnt); v != "0" {
		t.Errorf("the controller's own count %q, want 0 (zeroed by the reset)", v)
	}
	if v := value(t, out, run); v != "3" {
		t.Errorf("run %q, want 3: the count the decision was taken on", v)
	}
	if v := value(t, out, at); v != fmtFloat(unix(now)) {
		t.Errorf("auto reset timestamp %q, want %s", v, fmtFloat(unix(now)))
	}
	// the reset holds the zoo lock: the cluster is not idle, the run ends
	tr.probe["m1"] = "hold=0\nfree_mb=8000\nload=0.5\nrunners=0\nlocks=1\nunhealthy=1\n"
	out = tick(time.Minute)
	if v := value(t, out, run); v != "0" {
		t.Errorf("run under the reset's lock %q, want 0", v)
	}
	// the run the decision was taken on is still there after it ended (probes seconds apart, a scrape every 30 s)
	if v := value(t, out, `zoo_queue_cluster_unhealthy_run_last_probes{machine="m1",cluster="c1"}`); v != "3" {
		t.Errorf("last run %q, want 3", v)
	}
	// still unhealthy after the reset, within min_interval: the run grows past the threshold, no second reset
	tr.probe["m1"] = unhealthy
	for range 4 {
		out = tick(time.Minute)
	}
	if v := value(t, out, run); v != "4" {
		t.Errorf("run within min_interval %q, want 4", v)
	}
	if v := value(t, out, cnt); v != "4" {
		t.Errorf("count within min_interval %q, want 4", v)
	}
	if v := value(t, out, `zoo_queue_resets_total{machine="m1",cluster="c1",trigger="auto",result="failure"}`); v != "1" {
		t.Errorf("the reset that left the cluster unhealthy: failure count %q", v)
	}
}

func TestProbeDetailsOffByDefault(t *testing.T) {
	cl := &Cluster{WorkDir: "~/w1"}
	if s := ProbeScript(cl); strings.Contains(s, "ZQ_DETAILS=") {
		t.Error("the default probe asks for details")
	}
	if s := probeScript(cl, true); !strings.Contains(s, "export ZQ_DETAILS='1'") {
		t.Error("probe_details does not reach the probe")
	}
	p, err := ParseProbe("hold=0\nfree_mb=1\nrunners=0\nlocks=0\n")
	must(t, err)
	if p.Details || p.Leases != -1 || p.FinishedPods != -1 {
		t.Errorf("a probe without details: %+v", p)
	}
	// probe_details off: the families are announced, no samples
	cfg := testCfg(t)
	cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
	tr := &metricsTr{}
	e := newEngine(t, cfg, tr, "2026-12-08 23:00")
	_, err = e.Tick(context.Background())
	must(t, err)
	for _, s := range tr.scripts {
		if strings.Contains(s, "free_mb=") && strings.Contains(s, "ZQ_DETAILS=") {
			t.Error("probe_details off, but the probe asked for details")
		}
	}
	out := render(t, e, tm("2026-12-08 23:00"))
	for _, f := range []string{"zoo_queue_cluster_api_ok{", "zoo_queue_cluster_cleanup_leases{", "zoo_queue_cluster_finished_pods{"} {
		if strings.Contains(out, f) {
			t.Errorf("%s sample without probe_details", f)
		}
	}
}

func TestMetricsProbeDetails(t *testing.T) {
	cfg := testCfg(t)
	cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
	cfg.ProbeDetails = true
	tr := &metricsTr{down: map[string]bool{"m2": true}}
	// the machine answers, the cluster API does not (a dead port forward): no pod count
	tr.probe = map[string]string{"m1": "hold=0\nfree_mb=8000\nload=0.5\nrunners=0\nlocks=0\nunhealthy=1\nleases=2\napi_ok=0\n"}
	e := newEngine(t, cfg, tr, "2026-12-08 23:00")
	_, err := e.Tick(context.Background())
	must(t, err)
	asked := false
	for _, s := range tr.scripts {
		asked = asked || (strings.Contains(s, "free_mb=") && strings.Contains(s, "export ZQ_DETAILS='1'"))
	}
	if !asked {
		t.Error("probe_details on, but the probe did not ask for details")
	}
	out := render(t, e, tm("2026-12-08 23:00"))
	checkFormat(t, out)
	for series, want := range map[string]string{
		`zoo_queue_cluster_api_ok{machine="m1",cluster="c1"}`:               "0",
		`zoo_queue_cluster_cleanup_leases{machine="m1",cluster="c1"}`:       "2",
		`zoo_queue_cluster_finished_pods{machine="m1",cluster="c1"}`:        "", // not reported: not shown as 0
		`zoo_queue_cluster_api_ok{machine="m2",cluster="c1"}`:               "", // the machine did not answer: unknown
		`zoo_queue_cluster_cleanup_leases{machine="m2",cluster="c1"}`:       "",
		`zoo_queue_cluster_unhealthy_run_probes{machine="m1",cluster="c1"}`: "1",
	} {
		if got := value(t, out, series); got != want {
			t.Errorf("%s = %q, want %q", series, got, want)
		}
	}
	// the API answers again; finished pods counted
	tr.probe["m1"] = "hold=0\nfree_mb=8000\nload=0.5\nrunners=0\nlocks=0\nleases=0\napi_ok=1\nfinished_pods=37\n"
	_, err = e.Tick(context.Background())
	must(t, err)
	out = render(t, e, tm("2026-12-08 23:00"))
	for series, want := range map[string]string{
		`zoo_queue_cluster_api_ok{machine="m1",cluster="c1"}`:         "1",
		`zoo_queue_cluster_cleanup_leases{machine="m1",cluster="c1"}`: "0",
		`zoo_queue_cluster_finished_pods{machine="m1",cluster="c1"}`:  "37",
	} {
		if got := value(t, out, series); got != want {
			t.Errorf("%s = %q, want %q", series, got, want)
		}
	}
	// the details never decide anything: a cluster whose API is down but whose health check passes stays free
	if got := stateOf(t, out, "m1", "c1"); got != StFree {
		t.Errorf("state %s, want free", got)
	}
}

// probe.sh with ZQ_DETAILS=1 against a stub kubectl: leases in the work dir, the API check, the finished pods.
func TestProbeScriptDetails(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	dir := t.TempDir()
	w := filepath.Join(dir, "w")
	bin := filepath.Join(dir, "bin")
	must(t, os.MkdirAll(filepath.Join(w, "pending-cleanup"), 0o755))
	must(t, os.MkdirAll(bin, 0o755))
	for _, f := range []string{"storefront-zoo.json", "storefront-zoob.json", "notes.txt"} {
		must(t, os.WriteFile(filepath.Join(w, "pending-cleanup", f), []byte("{}"), 0o644))
	}
	must(t, os.WriteFile(filepath.Join(w, "kubeconfig"), []byte("x"), 0o600))
	// the stub: /readyz answers unless API_DOWN is set; get pods lists two finished pods
	stub := "#!/bin/sh\ncase \"$*\" in *readyz*) [ -z \"$API_DOWN\" ] ;; *'get pods'*) printf 'kube-system helm-install-a 0/1 Completed 0 1d\\nstorefront-zoo probe-x 0/1 Error 0 1h\\n' ;; *) exit 1 ;; esac\n"
	must(t, os.WriteFile(filepath.Join(bin, "kubectl"), []byte(stub), 0o755))
	run := func(details string, extraEnv ...string) string {
		cl := &Cluster{WorkDir: w}
		cmd := exec.Command("bash", "-s")
		cmd.Stdin = strings.NewReader(script("common.sh") + probeScript(cl, details == "1"))
		cmd.Env = append(append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "ZOO_HOLD_FILE="+filepath.Join(dir, "nohold")), extraEnv...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return string(out)
	}
	out := run("1")
	p, err := ParseProbe(out)
	must(t, err)
	if !p.Details || !p.APIOK || p.Leases != 2 || p.FinishedPods != 2 {
		t.Errorf("details: %+v\n%s", p, out)
	}
	p, err = ParseProbe(run("1", "API_DOWN=1"))
	must(t, err)
	if !p.Details || p.APIOK || p.Leases != 2 || p.FinishedPods != -1 {
		t.Errorf("API down: %+v", p)
	}
	out = run("0")
	if strings.Contains(out, "api_ok=") || strings.Contains(out, "leases=") {
		t.Errorf("details without ZQ_DETAILS:\n%s", out)
	}
}

func TestMetricsInvalidReasonsByClass(t *testing.T) {
	cfg := testCfg(t)
	cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
	e := newEngine(t, cfg, &metricsTr{}, "2026-12-08 23:00")
	e.st.Jobs = map[string]*JobState{"j": {Tasks: []*Task{
		{ID: "j#1#1", Machine: "m1", Cluster: "c1", Scenarios: map[string]*ScState{
			"a1": {Reasons: []string{
				"runner: unclean: not clean after 2 resets: cluster integrity: removed volume/x",
				"runner: unclean: not clean after 2 resets: cluster integrity: changed hosts",
				"no result",
			}},
			"a2": {Reasons: []string{
				"runner: unclean: not clean after 2 resets: reset: baseline not quiet after 12m",
				"runner: inject not effective: max(x) = 0",
				"hold file appeared during the run (contention)",
			}},
		}},
		{ID: "j#1#2", Scenarios: map[string]*ScState{"b1": {Reasons: []string{"no result"}}}}, // never placed: no cluster
	}}}
	out := render(t, e, tm("2026-12-08 23:00"))
	checkFormat(t, out)
	for class, want := range map[string]string{"integrity": "2", "unclean": "1", "inject": "1", "no_result": "1", "other": "1"} {
		if got := value(t, out, `zoo_queue_invalid_reasons{machine="m1",cluster="c1",class="`+class+`"}`); got != want {
			t.Errorf("class %s: %q, want %q", class, got, want)
		}
	}
	if strings.Contains(out, "volume/x") || strings.Contains(out, `machine=""`) {
		t.Error("reason text or an unplaced task in the metrics")
	}
}
