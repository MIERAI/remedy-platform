package runbook

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/obsgap"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/server"
)

func incident(id, env string, at time.Time, cat string) port.Incident {
	v := 1.0
	return port.Incident{ID: id, State: "report-only", CreatedAt: at,
		Symptom: contract.Symptom{Schema: contract.SchemaSymptom, ID: "sym-" + id, Kind: "sli-absent", Source: "prometheus-alerts", StartsAt: at,
			Fingerprint: "SLOMetricAbsent/x", Target: contract.Target{Kind: "k8s-workload", Namespace: "shop-" + env, Name: "api"},
			Labels: map[string]string{"alertname": "SLOMetricAbsent", "app": "api", "env": env, "namespace": "shop-" + env, "slo": "shop-api-availability"}},
		Diagnosis: &contract.Diagnosis{By: "ai", Model: "qwen", At: at,
			Conclusion: &contract.Conclusion{Category: cat, Layer: contract.L2Spec, Confidence: 0.8, Cause: "c"},
			Hypotheses: []contract.Hypothesis{{Statement: "the route label changed", Accepted: true, Claims: []contract.Claim{
				{Evidence: contract.Evidence{Query: `count by (route) (http_requests_total{namespace="shop-` + env + `"})`, Value: &v}, Expect: "> 0", Rechecked: true, Holds: true}}}},
			Excludes: []string{"no_traffic: other routes exist"}}}
}

// writeLegacy: a report as the platform renders it, without .incident.json (the old layout).
func writeLegacy(t *testing.T, dir string, inc port.Incident) {
	p := filepath.Join(dir, inc.CreatedAt.Format("2006-01-02"), inc.ID+".md")
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(server.RenderReport(inc, nil)), 0o644); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]any{"diagnosis": inc.Diagnosis})
	_ = os.WriteFile(strings.TrimSuffix(p, ".md")+".ai.json", b, 0o644)
}

func TestLegacyReportsGroupAndDraft(t *testing.T) {
	dir := t.TempDir()
	at := time.Date(2026, 11, 25, 2, 0, 0, 0, time.UTC)
	writeLegacy(t, dir, incident("inc-1", "dev", at, "observability_gap"))
	writeLegacy(t, dir, incident("inc-2", "prod", at.Add(time.Hour), "observability_gap"))
	writeLegacy(t, dir, incident("inc-3", "prod", at.Add(2*time.Hour), "probe_misconfiguration")) // alone: no runbook
	// a gap check next to inc-2
	g := obsgap.Gap{Key: "idle_target/shop/api", Verdict: obsgap.Verdict{Kind: obsgap.KindIdleTarget, Side: obsgap.SideAlert, Namespace: "shop-prod",
		Evidence: []contract.Evidence{{Name: "target_up", Query: `up{namespace="shop-prod",app="api"}`}}},
		Fixed: "shop/app.yaml 里已经没有看 app=\"api\" 的 SLO（定义已经改过）"}
	b, _ := json.Marshal(g)
	_ = os.WriteFile(filepath.Join(dir, "2026-11-25", "inc-2.obsgap.json"), b, 0o644)

	rs, err := LoadReports(dir)
	if err != nil || len(rs) != 3 {
		t.Fatalf("%v %d", err, len(rs))
	}
	r := rs[0]
	if !r.Legacy || r.Incident.Symptom.Target.Namespace != "shop-dev" || r.Incident.Symptom.Labels["slo"] != "shop-api-availability" ||
		r.Incident.Symptom.StartsAt != at || r.Incident.Diagnosis.Model != "qwen" || r.Incident.Symptom.Fingerprint != "SLOMetricAbsent/x" {
		t.Fatalf("%+v", r.Incident)
	}
	groups := Grouper{}.Group(rs)
	if len(groups) != 1 {
		t.Fatalf("%v", groups)
	}
	for sig, xs := range groups {
		if sig.Slug() != "observability-gap--shop-api" || len(xs) != 2 {
			t.Fatalf("%+v %d", sig, len(xs))
		}
		d1, err := Build(context.Background(), sig, xs, nil)
		if err != nil {
			t.Fatal(err)
		}
		d2, _ := Build(context.Background(), sig, xs, nil)
		if d1.Body != d2.Body {
			t.Fatal("not deterministic")
		}
		for _, want := range []string{"# Runbook 草稿：shop/api：observability_gap（SLOMetricAbsent）", `count by (route) (http_requests_total{namespace="<namespace>"})`,
			"调用方的出站指标", "已经没有看", "| inc-1 |", "目标没有流量", "app=api", "env=dev | prod"} {
			if !strings.Contains(d1.Body, want) {
				t.Errorf("missing %q in\n%s", want, d1.Body)
			}
		}
		// prose is optional and marked as the model's
		d3, _ := Build(context.Background(), sig, xs, func(context.Context, string) (string, string, error) {
			return "两次都是没有流量。", "qwen3.6:35b", nil
		})
		if !strings.Contains(d3.Body, "两次都是没有流量。") || !strings.Contains(d3.Body, "由模型 qwen3.6:35b") {
			t.Fatal(d3.Body)
		}
		if StripProse(d3.Body) != d1.Body {
			t.Fatalf("prose not separable:\n%s", d3.Body)
		}
	}
}

func TestNewReportsUseIncidentJSONAndLatestWins(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	at := time.Date(2026, 11, 25, 2, 0, 0, 0, time.UTC)
	old := incident("inc-1", "dev", at, "rule_gap")
	newer := incident("inc-1", "dev", at, "observability_gap")
	newer.Diagnosis.At = at.Add(48 * time.Hour)
	for dir, inc := range map[string]port.Incident{a: old, b: newer} {
		rep := &server.MarkdownReporter{Dir: dir}
		if _, err := rep.Report(context.Background(), inc); err != nil {
			t.Fatal(err)
		}
	}
	rs, err := LoadReports(a, b)
	if err != nil || len(rs) != 1 || rs[0].Legacy || Category(rs[0]) != "observability_gap" {
		t.Fatalf("%v %+v", err, rs)
	}
	// a human's correction decides the category
	rs[0].Incident.Outcome = &contract.Outcome{Human: "incorrect", Actual: "no_traffic"}
	if Category(rs[0]) != "no_traffic" {
		t.Fatal(Category(rs[0]))
	}
}

func TestMerge(t *testing.T) {
	body := BeginMarker + "\nnew\n" + EndMarker + "\n"
	if Merge("", body) != body {
		t.Fatal("empty")
	}
	human := "# Notes by a human\n\n" + BeginMarker + "\nold\n" + EndMarker + "\n\nmore human text\n"
	got := Merge(human, body)
	if got != "# Notes by a human\n\n"+body+"\nmore human text\n" {
		t.Fatalf("%q", got)
	}
	if got := Merge("plain\n", body); got != "plain\n\n"+body {
		t.Fatalf("%q", got)
	}
}

// fakeForge: one repo in a directory; PRs by branch.
type fakeForge struct {
	repo   string // checkout source
	prs    map[string]*port.PR
	opened int
	pushes int
	branch map[string]string // branch → file content after push/open
	rel    string
}

func (f *fakeForge) Checkout(context.Context, string) (string, error) {
	d, _ := os.MkdirTemp("", "rb-")
	_ = os.CopyFS(d, os.DirFS(f.repo))
	return d, nil
}
func (f *fakeForge) Open(_ context.Context, repo, branch, title, body, wd string) (port.PR, error) {
	f.opened++
	b, _ := os.ReadFile(filepath.Join(wd, f.rel))
	f.branch[branch] = string(b)
	pr := &port.PR{ID: "1", URL: "u", Branch: branch, State: "open"}
	f.prs[branch] = pr
	return *pr, nil
}
func (f *fakeForge) Push(_ context.Context, repo, branch, title, wd string) error {
	f.pushes++
	b, _ := os.ReadFile(filepath.Join(wd, f.rel))
	f.branch[branch] = string(b)
	return nil
}
func (f *fakeForge) ReadFile(_ context.Context, repo, ref, path string) ([]byte, error) {
	if s, ok := f.branch[ref]; ok {
		return []byte(s), nil
	}
	return nil, nil
}
func (f *fakeForge) Get(context.Context, string, string) (port.PR, error) { return port.PR{}, nil }
func (f *fakeForge) FindByBranch(_ context.Context, _, b string) (*port.PR, error) {
	return f.prs[b], nil
}
func (f *fakeForge) Comment(context.Context, string, string, string) error { return nil }

func TestPublishDedupe(t *testing.T) {
	repo := t.TempDir()
	f := &fakeForge{repo: repo, prs: map[string]*port.PR{}, branch: map[string]string{}, rel: "docs/runbooks/x--y.md"}
	p := &Publisher{Forge: f, Push: f, Reader: f, Repo: "o/r", Dir: "docs/runbooks", Footer: "footer"}
	d := Draft{Slug: "x--y", Signature: Signature{Category: "x", Workload: "y"}, Body: BeginMarker + "\nv1\n" + EndMarker + "\n"}
	r, err := p.Publish(context.Background(), d)
	if err != nil || r.Action != ActionOpened || f.opened != 1 {
		t.Fatalf("%+v %v", r, err)
	}
	// same draft again: nothing — also when only the model's paragraph differs
	d.Body = BeginMarker + "\nv1\n" + proseBegin + "\nwhatever\n" + proseEnd + "\n" + EndMarker + "\n"
	if r, _ = p.Publish(context.Background(), d); r.Action != ActionUnchanged || f.opened != 1 || f.pushes != 0 {
		t.Fatalf("%+v", r)
	}
	// a human adds a note on the PR branch; a new incident changes the draft → the same PR is updated, the note kept
	f.branch[Branch("x--y")] = "human note\n\n" + f.branch[Branch("x--y")]
	d.Body = BeginMarker + "\nv2\n" + EndMarker + "\n"
	if r, _ = p.Publish(context.Background(), d); r.Action != ActionUpdated || f.opened != 1 || f.pushes != 1 {
		t.Fatalf("%+v", r)
	}
	if got := f.branch[Branch("x--y")]; !strings.HasPrefix(got, "human note") || !strings.Contains(got, "v2") || strings.Contains(got, "v1") {
		t.Fatalf("%q", got)
	}
}

func TestRoutingTarget(t *testing.T) {
	r := Routing{Repos: []Route{
		{App: "storefront", Repo: "o/storefront"},
		{App: "shop-.*", Repo: "o/shop", Dir: "ops/runbooks"},
	}}
	if err := r.Check(); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		app, over, overDir, repo, dir string
		ok                            bool
	}{
		{"storefront", "", "", "o/storefront", DefaultDir, true},
		{"storefront-x", "", "", "", "", false}, // anchored
		{"shop-a", "", "", "o/shop", "ops/runbooks", true},
		{"other", "", "", "", "", false},
		{"other", "o/docs", "", "o/docs", DefaultDir, true}, // --repo wins
		{"shop-a", "", "x/y", "o/shop", "x/y", true},        // --dir wins
	}
	for _, c := range cases {
		repo, dir, ok := r.Target(Signature{Category: "c", App: c.app, Workload: "w"}, c.over, c.overDir)
		if repo != c.repo || dir != c.dir || ok != c.ok {
			t.Errorf("%+v: got %q %q %v", c, repo, dir, ok)
		}
	}
	if err := (Routing{Repos: []Route{{App: "a("}}}).Check(); err == nil {
		t.Error("bad route accepted")
	}
}
