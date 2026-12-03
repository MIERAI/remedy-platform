package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/fixer/sloplatform"
	"github.com/MIERAI/remedy-platform/internal/obsgap"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/propose"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

// vec: answers by the longest registered substring of the expression.
type vec map[string]float64

func (v vec) Vector(_ context.Context, expr string, _ time.Time) ([]prometheus.Sample, error) {
	best := ""
	for k := range v {
		if strings.Contains(expr, k) && len(k) > len(best) {
			best = k
		}
	}
	if best == "" {
		return nil, nil
	}
	return []prometheus.Sample{{Labels: map[string]string{"upstream": "catalog"}, Value: v[best]}}, nil
}

const defsDir = "../obsgap/testdata/defs"

// idleAPI: a report-only instance's 2026-11-25 state: api scraped, exports nothing, web calls only catalog.
func idleAPI() vec {
	return vec{`up{namespace="storefront-`: 1, `scrape_samples_scraped`: 0, `count by (upstream) (upstream_requests_total`: 4,
		`count(upstream_requests_total{`: 4, `sum(increase(upstream_requests_total{`: 0}
}

func absentSymptom(env, slo string) contract.Symptom {
	return contract.Symptom{Schema: contract.SchemaSymptom, ID: "sym-" + env + slo, Kind: "sli-absent", Source: "prometheus-alerts",
		StartsAt: time.Date(2026, 11, 25, 2, 11, 48, 0, time.UTC),
		Target:   contract.Target{Kind: "k8s-workload", Namespace: "storefront-" + env, Name: "api"},
		Labels:   map[string]string{"alertname": "SLOMetricAbsent", "slo": "storefront-" + slo, "namespace": "storefront-" + env, "app": "api", "route": "GET /products"}}
}

func gapHook(t *testing.T, q obsgap.Querier, openPRs bool) *ObsGap {
	return &ObsGap{Classifier: &obsgap.Classifier{Q: q, Source: "prometheus", Callers: &obsgap.Callers{Metric: "upstream_requests_total", Label: "upstream"}},
		Defs: func(context.Context) (*obsgap.Defs, func(), error) {
			d, errs := obsgap.LoadDefs(defsDir, "")
			if len(errs) > 0 {
				return nil, nil, errs[0]
			}
			return d, func() {}, nil
		}, Repo: "MIERAI/defs", Reports: t.TempDir(), OpenPRs: openPRs}
}

func TestObsGapOneIncidentPerGap(t *testing.T) {
	st := newStore()
	h := gapHook(t, idleAPI(), true)
	s, err := New(Deps{Store: st, Diagnoser: nopDiag{}, Proposer: &fakeProposer{}, Forge: &fakeForge{prs: map[string]port.PR{}}, Verifier: newVerifier(), ObsGap: h}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	var opened []string
	for _, env := range []string{"dev", "staging", "prod"} {
		for _, slo := range []string{"api-availability", "api-latency"} {
			sy := absentSymptom(env, slo)
			inc := port.Incident{ID: "inc-" + env + "-" + slo, Symptom: sy, CreatedAt: sy.StartsAt,
				Diagnosis: &contract.Diagnosis{By: "ai", Model: "m", Conclusion: &contract.Conclusion{Category: "observability_gap", Layer: contract.L2Spec}}}
			var r Report
			s.obsGap(context.Background(), &r, inc, sy.StartsAt)
			if len(r.Errors) > 0 || len(r.Gaps) != 1 {
				t.Fatalf("%+v", r)
			}
			opened = append(opened, r.Opened...)
			b, _ := os.ReadFile(r.Gaps[0])
			if !strings.Contains(string(b), "目标没有流量") || !strings.Contains(string(b), "observability_gap") {
				t.Fatalf("%s", b)
			}
		}
	}
	if len(opened) != 1 {
		t.Fatalf("one gap incident for six incidents, got %v", opened)
	}
	gi, _ := st.GetIncident(context.Background(), opened[0])
	d := gi.Diagnosis
	if gi.State != StateDiagnosed || gi.Symptom.Source != SourceObsGap || gi.Symptom.Target.Repo != "MIERAI/defs" || d.Rule != "obsgap/idle_target" ||
		d.Conclusion.Layer != contract.L2Spec || d.Fix.Op != obsgap.OpRetireSLO || d.Verify == nil {
		t.Fatalf("%+v %+v", gi, d)
	}

	// the normal propose path: L2 in scope, verify present, the plugin lands it in a checkout
	fx := &pluginFixer{}
	fg := &dirForge{src: defsDir}
	pp := &propose.Proposer{Store: st, Forge: fg, Fixer: fx}
	res, err := pp.Handle(context.Background(), propose.Input{Incident: gi.ID, Symptom: gi.Symptom, Diagnosis: *d})
	if err != nil {
		t.Fatal(err)
	}
	if res.Action != propose.ActionOpen || fg.opened != 1 || !strings.Contains(fg.body, "api-latency") {
		t.Fatalf("%+v body %q", res, fg.body)
	}
	if strings.Contains(fg.after, "name: api-availability") || !strings.Contains(fg.after, "slos: [web-availability, web-latency, order-intake]") {
		t.Fatalf("change not landed:\n%s", fg.after)
	}
}

func TestObsGapAppSideAndOthers(t *testing.T) {
	st := newStore()
	q := idleAPI()
	q[`sum(increase(upstream_requests_total{`] = 250 // callers do call api: its export is broken
	h := gapHook(t, q, true)
	s, _ := New(Deps{Store: st, Diagnoser: nopDiag{}, Proposer: &fakeProposer{}, Forge: &fakeForge{prs: map[string]port.PR{}}, Verifier: newVerifier(), ObsGap: h}, Options{})
	sy := absentSymptom("prod", "api-availability")
	var r Report
	s.obsGap(context.Background(), &r, port.Incident{ID: "inc-1", Symptom: sy}, sy.StartsAt)
	if len(r.Opened) != 0 || len(r.Gaps) != 1 {
		t.Fatalf("%+v", r)
	}
	b, _ := os.ReadFile(r.Gaps[0])
	if !strings.Contains(string(b), "应用 / 部署一侧") || !strings.Contains(string(b), "不在告警 / SLO 定义一侧") {
		t.Fatalf("%s", b)
	}
	// not an absent SLI: no check
	var r2 Report
	other := sy
	other.Kind, other.Labels = "latency-burn", map[string]string{"alertname": "ErrorBudgetBurn"}
	s.obsGap(context.Background(), &r2, port.Incident{ID: "inc-2", Symptom: other}, sy.StartsAt)
	if len(r2.Gaps) != 0 {
		t.Fatal("checked a non-absent symptom")
	}
}

func TestObsGapConfigChecks(t *testing.T) {
	dir := t.TempDir()
	write := func(s string) string {
		p := filepath.Join(dir, "remedy.yaml")
		_ = os.WriteFile(p, []byte(withMode(s)), 0o644)
		return p
	}
	base := "sources: {prometheus: {type: prometheus, url: http://x}}\nrules: [r]\nstate: s\n"
	for name, c := range map[string]string{
		"both defs":        "observability_gap: {source: prometheus, definitions: {repo: a/b, dir: d}}\n",
		"no defs":          "observability_gap: {source: prometheus}\n",
		"bad source":       "observability_gap: {source: x, definitions: {dir: d}}\n",
		"open_prs no repo": "observability_gap: {source: prometheus, definitions: {dir: d}, open_prs: true}\n",
		"callers half":     "observability_gap: {source: prometheus, definitions: {dir: d}, callers: {metric: m}}\n",
	} {
		if _, err := LoadConfig(write(base + c)); err == nil || !strings.Contains(err.Error(), "observability_gap") {
			t.Errorf("%s: %v", name, err)
		}
	}
	c, err := LoadConfig(write(base + "observability_gap: {source: prometheus, definitions: {dir: d}, callers: {metric: m, label: upstream, window: 15m}}\n"))
	if err != nil || c.ObsGap.Callers.Window != Duration(15*time.Minute) {
		t.Fatalf("%v %+v", err, c)
	}
}

// pluginFixer: runs the slo-platform plugin in-process.
type pluginFixer struct{}

func (pluginFixer) Capabilities(context.Context, string) ([]string, error) {
	return sloplatform.Ops(), nil
}
func (pluginFixer) Apply(_ context.Context, plugin, workdir string, _ contract.Target, c contract.FixSpec) (contract.PluginResponse, error) {
	if plugin != obsgap.Plugin {
		return contract.PluginResponse{}, nil
	}
	return sloplatform.Handle(contract.PluginRequest{Schema: contract.SchemaPlugin, Op: "apply", Workdir: workdir, Change: &c}), nil
}

// dirForge: Checkout copies the definitions; Open records the result.
type dirForge struct {
	fakeForge
	src         string
	opened      int
	body, after string
}

func (f *dirForge) Checkout(context.Context, string) (string, error) {
	d, err := os.MkdirTemp("", "defs-")
	if err != nil {
		return "", err
	}
	b, err := os.ReadFile(filepath.Join(f.src, "storefront", "app.yaml"))
	if err != nil {
		return "", err
	}
	_ = os.MkdirAll(filepath.Join(d, "storefront"), 0o755)
	return d, os.WriteFile(filepath.Join(d, "storefront", "app.yaml"), b, 0o644)
}

func (f *dirForge) Open(_ context.Context, repo, branch, title, body, workdir string) (port.PR, error) {
	f.opened++
	f.body = body
	b, _ := os.ReadFile(filepath.Join(workdir, "storefront", "app.yaml"))
	f.after = string(b)
	return port.PR{ID: "1", URL: "https://example/pr/1", Repo: repo, Branch: branch, State: "open"}, nil
}

func TestObsGapRetiredSLOIsFixed(t *testing.T) {
	h := gapHook(t, idleAPI(), true)
	sy := absentSymptom("prod", "api-gone")
	g, err := h.Check(context.Background(), sy)
	if err != nil || g.Verdict.Kind != obsgap.KindSLOGone || g.Fixed == "" || g.Fix != nil {
		t.Fatalf("%+v %v", g, err)
	}
	// an unknown app is an error, not "fixed"
	sy.Labels["namespace"], sy.Labels["slo"] = "other-prod", "other-x"
	if _, err := h.Check(context.Background(), sy); err == nil {
		t.Fatal("unknown app")
	}
}
