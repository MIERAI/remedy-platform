package propose

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/fixer"
	"github.com/MIERAI/remedy-platform/internal/fixer/apifactory"
	"github.com/MIERAI/remedy-platform/internal/forge/localgit"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/store"
)

var update = flag.Bool("update", false, "rewrite golden files")

func f64(v float64) *float64 { return &v }

var t0 = time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

func symptomA(repo string) contract.Symptom {
	return contract.Symptom{Schema: contract.SchemaSymptom, ID: "sym-1", Fingerprint: "fp-hot", Kind: "latency-burn",
		Target: contract.Target{Kind: "factory-api", Name: "inventory", Namespace: "storefront", API: "inventory.adjust-stock", Repo: repo},
		Source: "alertmanager", StartsAt: time.Date(2026, 12, 15, 9, 12, 0, 0, time.UTC),
		Summary: "写入 p99 80ms → 2s(限时抢购)"}
}

func diagnosisA(top3 float64) contract.Diagnosis {
	return contract.Diagnosis{Schema: contract.SchemaDiagnosis, ID: "diag-1", Symptom: "sym-1", By: "rule", Rule: "hotspot-row-lock",
		Hypotheses: []contract.Hypothesis{{Statement: "热点", Accepted: true, Claims: []contract.Claim{
			{Evidence: contract.Evidence{Name: "top3_share", Source: "prometheus", Query: `max_over_time(factory_hotkey_top_share{api="inventory.adjust-stock",top="3"}[1h])`, Window: "1h", Value: f64(top3), At: t0}, Rechecked: true, Holds: true},
			{Evidence: contract.Evidence{Name: "window_full", Source: "prometheus", Query: `factory_hotkey_window_writes{api="inventory.adjust-stock"}`, Value: f64(5210), At: t0}, Rechecked: true, Holds: true},
			{Evidence: contract.Evidence{Name: "cpu_ratio", Source: "prometheus", Query: `rate(container_cpu_usage_seconds_total{pod=~"inventory-.*"}[5m]) / on() kube_pod_container_resource_limits{resource="cpu"}`, Value: f64(0.31), At: t0}, Rechecked: true, Holds: true},
		}}, {Statement: "CPU 饱和", Accepted: false, Claims: []contract.Claim{
			{Evidence: contract.Evidence{Name: "ignored", Source: "prometheus", Query: "x", Value: f64(1), At: t0}},
		}}},
		Conclusion: &contract.Conclusion{Cause: "同一行被大量并发更新,请求在等行锁(热点)", Category: "hotspot", Layer: contract.L2Spec},
		Excludes:   []string{"L1-scale-out"},
		Fix:        &contract.FixSpec{Plugin: "api-factory", Op: "set", Path: "同时抢", Value: "是"},
		Verify:     &contract.VerifySpec{Source: "prometheus", Query: `histogram_quantile(0.99, rate(factory_hotkey_write_seconds_bucket{api="inventory.adjust-stock"}[1h]))`, Expect: "< 0.5", Within: "7d"},
		At:         t0}
}

func TestEligible(t *testing.T) {
	ok := diagnosisA(0.93)
	cases := map[string]func(d *contract.Diagnosis){
		"report-only":   func(d *contract.Diagnosis) { d.ReportOnly, d.Reason = true, "准确率未达标" },
		"no conclusion": func(d *contract.Diagnosis) { d.Conclusion = nil },
		"L0":            func(d *contract.Diagnosis) { d.Conclusion.Layer = contract.L0NoFix },
		"no fix":        func(d *contract.Diagnosis) { d.Fix = nil },
		"no op":         func(d *contract.Diagnosis) { d.Fix.Op = "" },
	}
	if e, why := Eligible(ok); !e {
		t.Fatalf("eligible diagnosis rejected: %s", why)
	}
	for name, mut := range cases {
		d := diagnosisA(0.93)
		c := *d.Conclusion
		d.Conclusion = &c
		f := *d.Fix
		d.Fix = &f
		mut(&d)
		if e, why := Eligible(d); e || why == "" {
			t.Errorf("%s: eligible=%v why=%q", name, e, why)
		}
		if _, err := Build("inc", symptomA("/r"), d, nil, t0); !errors.Is(err, ErrNoProposal) {
			t.Errorf("%s: Build err = %v", name, err)
		}
	}
}

func TestProposalIDStable(t *testing.T) {
	a, err := Build("inc-1", symptomA("/r"), diagnosisA(0.93), nil, t0)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := Build("inc-2", symptomA("/r"), diagnosisA(0.5), nil, t0.Add(time.Hour))
	if a.ID != b.ID {
		t.Fatalf("id changed with evidence/time: %s vs %s", a.ID, b.ID)
	}
	if !strings.HasPrefix(a.ID, "hotspot/inventory.adjust-stock/") || len(a.ID) != len("hotspot/inventory.adjust-stock/")+8 {
		t.Fatalf("id = %s", a.ID)
	}
	d := diagnosisA(0.93)
	d.Fix.Value = "否"
	c, _ := Build("inc-1", symptomA("/r"), d, nil, t0)
	if c.ID == a.ID {
		t.Fatal("different change, same id")
	}
	if Branch(a.ID) != "remedy/hotspot-inventory.adjust-stock-"+a.ID[len(a.ID)-8:] {
		t.Fatalf("branch = %s", Branch(a.ID))
	}
	if len(a.Evidence) != 3 { // the unaccepted hypothesis' evidence is left out
		t.Fatalf("evidence = %d", len(a.Evidence))
	}
	// ProposalField never changes the hash.
	f := *d.Fix
	f.Fields = map[string]any{ProposalField: "x"}
	g := *d.Fix
	if ChangeHash(f) != ChangeHash(g) {
		t.Fatal("proposal field changed the hash")
	}
}

func ev(name string, v float64) contract.Evidence {
	return contract.Evidence{Name: name, Value: f64(v)}
}

func TestEvidenceSimilar(t *testing.T) {
	then := []contract.Evidence{ev("a", 0.9), ev("b", 1000), ev("z", 0), {Name: "t", Text: "x"}}
	cases := []struct {
		name string
		now  []contract.Evidence
		want bool
	}{
		{"same", []contract.Evidence{ev("a", 0.9), ev("b", 1000)}, true},
		{"+20% edge", []contract.Evidence{ev("a", 1.08), ev("b", 800)}, true},
		{"+21%", []contract.Evidence{ev("a", 1.09)}, false},
		{"-21%", []contract.Evidence{ev("b", 789)}, false},
		{"new numeric evidence", []contract.Evidence{ev("a", 0.9), ev("c", 1)}, false},
		{"zero stays zero", []contract.Evidence{ev("z", 0)}, true},
		{"zero became non-zero", []contract.Evidence{ev("z", 0.01)}, false},
		{"text ignored", []contract.Evidence{{Name: "t", Text: "changed"}}, true},
		{"nothing numeric", nil, true},
	}
	for _, c := range cases {
		if got := EvidenceSimilar(then, c.now, DefaultTolerance); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

func golden(t *testing.T, name, got string) {
	t.Helper()
	p := filepath.Join("testdata", name)
	if *update {
		os.MkdirAll("testdata", 0o755)
		os.WriteFile(p, []byte(got), 0o644)
		return
	}
	want, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("%v (go test -update)", err)
	}
	if string(want) != got {
		t.Fatalf("%s mismatch:\n--- got\n%s\n--- want\n%s", name, got, want)
	}
}

func TestBodyGoldenRule(t *testing.T) {
	p, _ := Build("inc-20261215-0003", symptomA("/r"), diagnosisA(0.93), nil, t0)
	body := Body(p, BodyInput{Symptom: symptomA("/r"), FixSummary: "AdjustStock 的设计书: 同时抢 改成 是"})
	golden(t, "body-rule.md", "# "+Title(p)+"\n\n"+body)
	for _, s := range []string{"## 发生了什么", "## 为什么是这个原因(证据)", "## 为什么修在这一层(排除了哪些修法)", "## 合并后怎么确认修好了", Footer()} {
		if !strings.Contains(body, s) {
			t.Errorf("body lacks %q", s)
		}
	}
	golden(t, "comment.md", CommentBody(p, t0.Add(2*time.Hour)))
}

func TestBodyGoldenAI(t *testing.T) {
	s := contract.Symptom{Kind: "output-violation", Target: contract.Target{Kind: "factory-api", API: "jobs.get-job-summary", Repo: "/r"},
		StartsAt: t0, Summary: "success_rate = 1.2 | 超出 [0,1]"}
	d := contract.Diagnosis{By: "ai", Model: "claude-opus-5-5",
		Hypotheses: []contract.Hypothesis{{Accepted: true, Claims: []contract.Claim{
			{Evidence: contract.Evidence{Name: "replay", Source: "capture", Query: "replay capture 2026-11-07T07:00:05Z", Text: "复现: success_rate=1.2", At: t0}},
			{Evidence: contract.Evidence{Name: "violations_24h", Source: "prometheus", Query: "sum(increase(factory_output_violations_total[24h]))", Window: "24h", Value: f64(17), At: t0}},
		}}},
		Conclusion: &contract.Conclusion{Cause: "成功率的分母用了全部任务(含未完成),例子没有覆盖有未完成任务的情况", Category: "logic-error", Layer: contract.L2Spec, Confidence: 0.87},
		Excludes:   []string{"L3-code", "custom-x"},
		Fix:        &contract.FixSpec{Plugin: "api-factory", Op: "append-example", File: "design/jobs/GetJobSummary.yaml", Fields: map[string]any{"capture": "{}"}, NeedsHuman: []string{"结果"}},
	}
	p, err := Build("inc-20261108-0001", s, d, []string{"logic-error/jobs.get-job-summary/00000000"}, t0)
	if err != nil {
		t.Fatal(err)
	}
	body := Body(p, BodyInput{Symptom: s, Rejection: &Rejection{Found: true, Reason: "这里本来就这样", At: t0.Add(-72 * time.Hour)}})
	golden(t, "body-ai.md", "# "+Title(p)+"\n\n"+body)
}

// ---- Proposer / Opener end to end on a local repo ----

// inproc: port.Fixer calling the api-factory plugin in process.
type inproc struct{ fail error }

func (f inproc) Capabilities(context.Context, string) ([]string, error) { return apifactory.Ops(), nil }
func (f inproc) Apply(_ context.Context, _ string, wd string, t contract.Target, c contract.FixSpec) (contract.PluginResponse, error) {
	if f.fail != nil {
		return contract.PluginResponse{}, f.fail
	}
	files, sum, err := apifactory.Apply(wd, t, c)
	if err != nil {
		return contract.PluginResponse{}, err
	}
	return contract.PluginResponse{Schema: contract.SchemaPlugin, OK: true, FilesChanged: files, Summary: sum}, nil
}

func targetRepo(t *testing.T) string {
	t.Helper()
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	src := "../fixer/apifactory/testdata/repo"
	if out, err := exec.Command("cp", "-R", src+"/.", dir).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "-A"}, {"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "commit", "-qm", "init"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
	return dir
}

func newProposer(t *testing.T, fx port.Fixer) (*Proposer, *localgit.Forge, *store.Store, *time.Time) {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	now := t0
	clock := func() time.Time { return now }
	st.Now = clock
	fg := localgit.New()
	fg.Now = clock
	return &Proposer{Store: st, Forge: fg, Fixer: fx, Now: clock}, fg, st, &now
}

func TestProposerFlow(t *testing.T) {
	ctx := context.Background()
	repo := targetRepo(t)
	p, fg, st, now := newProposer(t, inproc{})
	in := Input{Incident: "inc-1", Symptom: symptomA(repo), Diagnosis: diagnosisA(0.93)}

	r, err := p.Handle(ctx, in)
	if err != nil || r.Action != ActionOpen || r.PR == nil {
		t.Fatalf("first: %+v %v", r, err)
	}
	st.PutIncident(ctx, port.Incident{ID: "inc-1", State: "pr-open", Symptom: in.Symptom, Proposal: r.Proposal, PR: r.PR})
	m, _ := fg.Show(ctx, repo, r.PR.ID)
	if !strings.HasPrefix(m.Title, "[remedy] inventory.adjust-stock: 把 同时抢 改成 是") || !strings.Contains(m.Body, "> AdjustStock 的设计书: 同时抢 改成 是") {
		t.Fatalf("title=%q body=%q", m.Title, m.Body)
	}
	// The design file on the branch carries the remedy comment.
	out, _ := exec.Command("git", "-C", repo, "show", r.PR.Branch+":design/inventory/AdjustStock.yaml").Output()
	if !strings.Contains(string(out), "同时抢: 是  # remedy: "+r.Proposal.ID) {
		t.Fatalf("branch file:\n%s", out)
	}

	// Same symptom again while the PR is open → comment only.
	*now = now.Add(time.Hour)
	in2 := in
	in2.Incident = "inc-2"
	r, err = p.Handle(ctx, in2)
	if err != nil || r.Action != ActionComment {
		t.Fatalf("dedupe: %+v %v", r, err)
	}
	m, _ = fg.Show(ctx, repo, r.PR.ID)
	if len(m.Comments) != 1 || !strings.Contains(m.Comments[0].Body, "证据更新") {
		t.Fatalf("comments = %+v", m.Comments)
	}

	// The human rejects it; the rejection is recorded.
	if err := fg.Close(ctx, repo, r.PR.ID, "这个 SKU 的抢购只有一次,不需要分桶"); err != nil {
		t.Fatal(err)
	}
	closed, _ := fg.Get(ctx, repo, r.PR.ID)
	if err := RecordRejection(ctx, st, *r.Proposal, closed, *now); err != nil {
		t.Fatal(err)
	}
	// Similar evidence (+10%) → skip, citing the reason.
	r, err = p.Handle(ctx, Input{Incident: "inc-3", Symptom: symptomA(repo), Diagnosis: diagnosisA(0.93 * 1.1)})
	if err != nil || r.Action != ActionSkip || !strings.Contains(r.Reason, "只有一次") {
		t.Fatalf("rejection memory: %+v %v", r, err)
	}
	// Significantly changed evidence (top3 0.93 → 0.5) → proposed again, mentioning the rejection.
	r, err = p.Handle(ctx, Input{Incident: "inc-4", Symptom: symptomA(repo), Diagnosis: diagnosisA(0.5)})
	if err != nil || r.Action != ActionOpen {
		t.Fatalf("re-propose: %+v %v", r, err)
	}
	m, _ = fg.Show(ctx, repo, r.PR.ID)
	if !strings.Contains(m.Body, "## 之前被拒绝过") || !strings.Contains(m.Body, "只有一次") || len(m.History) != 1 {
		t.Fatalf("re-proposed body/history: %+v", m)
	}

	// Report-only → no PR.
	d := diagnosisA(0.93)
	d.ReportOnly, d.Reason = true, "AI 类别准确率 82% < 90%"
	r, err = p.Handle(ctx, Input{Incident: "inc-5", Symptom: symptomA(repo), Diagnosis: d})
	if err != nil || r.Action != ActionNone || !strings.Contains(r.Reason, "82%") {
		t.Fatalf("report-only: %+v %v", r, err)
	}
}

func TestRateLimitDefers(t *testing.T) {
	ctx := context.Background()
	repo := targetRepo(t)
	p, _, st, now := newProposer(t, inproc{})
	p.MaxPRsPerDay = 2
	diag := func(op string, fields map[string]any, path string, value any) contract.Diagnosis {
		d := diagnosisA(0.93)
		d.Fix = &contract.FixSpec{Plugin: "api-factory", Op: op, Path: path, Value: value, Fields: fields}
		return d
	}
	ds := []contract.Diagnosis{
		diag("set", nil, "同时抢", "是"),
		diag("set-load", map[string]any{"qps": 300.0}, "", nil),
		diag("add-rule", map[string]any{"table": "stock", "constraint": "c1"}, "", nil),
	}
	var got []Action
	for i, d := range ds {
		inc := "inc-" + string(rune('a'+i))
		r, err := p.Handle(ctx, Input{Incident: inc, Symptom: symptomA(repo), Diagnosis: d})
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, r.Action)
		if r.PR != nil {
			st.PutIncident(ctx, port.Incident{ID: inc, State: "pr-open", Proposal: r.Proposal, PR: r.PR})
		}
	}
	if got[0] != ActionOpen || got[1] != ActionOpen || got[2] != ActionDefer {
		t.Fatalf("actions = %v", got)
	}
	*now = now.Add(25 * time.Hour) // a day later the deferred one goes through
	r, err := p.Handle(ctx, Input{Incident: "inc-c", Symptom: symptomA(repo), Diagnosis: ds[2]})
	if err != nil || r.Action != ActionOpen {
		t.Fatalf("after a day: %+v %v", r, err)
	}
}

func TestOpenerFailureLeavesNothing(t *testing.T) {
	ctx := context.Background()
	// Private TMPDIR: other packages' tests running in parallel also create remedy-checkout-* dirs.
	t.Setenv("TMPDIR", t.TempDir())
	repo := targetRepo(t)
	_, fg, _, _ := newProposer(t, nil)
	prop, _ := Build("inc-1", symptomA(repo), diagnosisA(0.93), nil, t0)
	before, _ := os.ReadDir(os.TempDir())
	o := &Opener{Forge: fg, Fixer: inproc{fail: errors.New("plugin crashed")}}
	if _, err := o.Open(ctx, prop, BodyInput{}); err == nil {
		t.Fatal("want error")
	}
	// Change already applied → the fixer refuses → nothing either.
	bad := prop
	bad.Change.File = "design/runs/ConsumeJobQuota.yaml"
	bad.Change.Value = "是"
	o.Fixer = inproc{}
	if _, err := o.Open(ctx, bad, BodyInput{}); err == nil {
		t.Fatal("want error for a no-op change")
	}
	out, _ := exec.Command("git", "-C", repo, "branch", "--list", "remedy/*").Output()
	if strings.TrimSpace(string(out)) != "" {
		t.Fatalf("branches left: %s", out)
	}
	if prs, _ := fg.List(ctx, repo); len(prs) != 0 {
		t.Fatalf("PRs left: %+v", prs)
	}
	after, _ := os.ReadDir(os.TempDir())
	n := func(es []os.DirEntry) int {
		c := 0
		for _, e := range es {
			if strings.HasPrefix(e.Name(), "remedy-checkout-") {
				c++
			}
		}
		return c
	}
	if n(after) > n(before) {
		t.Fatalf("checkout dirs left behind: %d → %d", n(before), n(after))
	}
}

func TestProposerDoesNotRepeatATriedFix(t *testing.T) {
	ctx := context.Background()
	repo := targetRepo(t)
	p, _, _, _ := newProposer(t, inproc{})
	in := Input{Incident: "inc-1", Symptom: symptomA(repo), Diagnosis: diagnosisA(0.93)}
	prop, err := Build(in.Incident, in.Symptom, in.Diagnosis, nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	in.PreviousFixes = []string{prop.ID}
	r, err := p.Handle(ctx, in)
	if err != nil || r.Action != ActionNone || r.PR != nil || !strings.Contains(r.Reason, "已经试过") {
		t.Fatalf("%+v %v", r, err)
	}
}

// proposal.target is the object the change edits: a resync of a Service while the symptom is on its caller targets
// the Service (AIOpsLab feedback); every other change, and a resync of the symptom's own workload, the symptom's target.
func TestChangedTarget(t *testing.T) {
	s := contract.Symptom{Target: contract.Target{Kind: "k8s-workload", Name: "frontend", Namespace: "shop-prod", Repo: "r"}}
	resync := func(kind, name string) contract.FixSpec {
		return contract.FixSpec{Plugin: "gitops", Op: "resync", Fields: map[string]any{"kind": kind, "name": name}}
	}
	revertChange := func(kind, name string) contract.FixSpec {
		return contract.FixSpec{Plugin: "gitops", Op: "revert-change", Fields: map[string]any{"kind": kind, "name": name}}
	}
	for _, tc := range []struct {
		c    contract.FixSpec
		want contract.Target
	}{
		{resync("Service", "users"), contract.Target{Kind: "Service", Name: "users", Namespace: "shop-prod", Repo: "r"}},
		{resync("Deployment", "users"), contract.Target{Kind: "k8s-workload", Name: "users", Namespace: "shop-prod", Repo: "r"}},
		{resync("Deployment", "frontend"), s.Target},
		{contract.FixSpec{Plugin: "gitops", Op: "rollback", Fields: map[string]any{"name": "users"}}, s.Target},
		// revert-change of an upstream workload's commit (action_policy.revert_upstream): workloads only
		{revertChange("StatefulSet", "postgres"), contract.Target{Kind: "k8s-workload", Name: "postgres", Namespace: "shop-prod", Repo: "r"}},
		{revertChange("Deployment", "frontend"), s.Target},
		{revertChange("Service", "users"), s.Target},
		{revertChange("", "users"), s.Target},
		{contract.FixSpec{Plugin: "gitops", Op: "revert-change", Fields: map[string]any{}}, s.Target},
	} {
		if got := ChangedTarget(s, tc.c); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%v: %+v, want %+v", tc.c.Fields, got, tc.want)
		}
	}
}

// The fixer client reports "success but changed nothing" (the change is already in the repository): a terminal
// no-op Refusal, not a plain error the loop would retry every pass.
func TestOpenerNoChangeIsTerminalRefusal(t *testing.T) {
	_, fg, _, _ := newProposer(t, nil)
	prop, _ := Build("inc-1", symptomA(targetRepo(t)), diagnosisA(0.93), nil, t0)
	o := &Opener{Forge: fg, Fixer: inproc{fail: fmt.Errorf("fixer: plugin p apply: %w", fixer.ErrNoChange)}}
	_, err := o.Open(context.Background(), prop, BodyInput{})
	var ref *Refusal
	if !errors.As(err, &ref) || !ref.NoOp || !errors.Is(err, ErrFixerRefused) {
		t.Fatalf("err = %v, want a NoOp Refusal", err)
	}
}
