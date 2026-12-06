package propose

import (
	"context"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// recForge: a forge that records what reached it (no git).
type recForge struct {
	t         *testing.T
	checkouts int
	opened    []string // bodies
}

func (f *recForge) Open(_ context.Context, repo, branch, _, body, _ string) (port.PR, error) {
	f.opened = append(f.opened, body)
	return port.PR{ID: "1", Repo: repo, Branch: branch, State: "open", URL: "local://" + branch}, nil
}
func (f *recForge) Get(context.Context, string, string) (port.PR, error)           { return port.PR{}, nil }
func (f *recForge) FindByBranch(context.Context, string, string) (*port.PR, error) { return nil, nil }
func (f *recForge) Comment(context.Context, string, string, string) error          { return nil }
func (f *recForge) Checkout(context.Context, string) (string, error) {
	f.checkouts++
	return f.t.TempDir(), nil
}

// okFixer: accepts every change.
type okFixer struct{}

func (okFixer) Capabilities(context.Context, string) ([]string, error) { return nil, nil }
func (okFixer) Apply(context.Context, string, string, contract.Target, contract.FixSpec) (contract.PluginResponse, error) {
	return contract.PluginResponse{Schema: contract.SchemaPlugin, OK: true, Summary: "ok"}, nil
}

var probeFix = contract.FixSpec{Plugin: "gitops", Op: "set-probe", Fields: map[string]any{"probe": "liveness", "failure_threshold": 5.0}}

var exampleDefaults = map[string]contract.VerifySpec{
	"probe_misconfiguration": {Source: "prometheus", Query: `sum(increase(kube_pod_container_status_restarts_total{namespace="$namespace",pod=~"$name-.*"}[1h])) or vector(0)`,
		Expect: "== 0", Within: "3d", Hold: "6h"},
	"resource_limit_misconfiguration": {Source: "prometheus", Query: `restarts{namespace="$namespace",team="$label_team"}`, Expect: "== 0", Within: "7d", Hold: "24h"},
	"memory_leak": {Source: "prometheus", Query: `restarts{namespace="$namespace"}`, Expect: "== 0", Within: "7d", Hold: "24h",
		Cause: &contract.VerifyCheck{Source: "prometheus", Query: `deriv(ws{namespace="$namespace"}[6h])`, Expect: "< 1000"}},
}

func scopeProposer(t *testing.T, defaults map[string]contract.VerifySpec) (*Proposer, *recForge) {
	p, _, _, _ := newProposer(t, okFixer{})
	f := &recForge{t: t}
	p.Forge, p.VerifyDefaults = f, defaults
	return p, f
}

// An AI proposal of a category with a default verify spec opens a PR carrying the expanded spec.
func TestDefaultVerifyOpensPR(t *testing.T) {
	p, f := scopeProposer(t, exampleDefaults)
	r, err := p.Handle(context.Background(), Input{Incident: "inc-1", Symptom: gitopsSymptom(), Diagnosis: gitopsDiagnosis("probe_misconfiguration", probeFix, nil)})
	if err != nil || r.Action != ActionOpen || len(f.opened) != 1 {
		t.Fatalf("%+v %v", r, err)
	}
	v := r.Proposal.Verify
	want := `{namespace="storefront-prod",pod=~"api-.*"}`
	if v == nil || !strings.Contains(v.Query, want) || v.Expect != "== 0" || v.Hold != "6h" || v.Mitigation {
		t.Fatalf("verify %+v", v)
	}
	if !strings.Contains(f.opened[0], want) {
		t.Fatalf("PR body does not show the verify query:\n%s", f.opened[0])
	}
	if exampleDefaults["probe_misconfiguration"].Query == v.Query {
		t.Fatal("template modified in place")
	}
}

// No verify spec anywhere → report-only, nothing reaches the forge; the proposal is kept for the report.
func TestNoVerifyIsReportOnly(t *testing.T) {
	p, f := scopeProposer(t, nil)
	r, err := p.Handle(context.Background(), Input{Incident: "inc-1", Symptom: gitopsSymptom(), Diagnosis: gitopsDiagnosis("probe_misconfiguration", probeFix, nil)})
	if err != nil || r.Action != ActionNone || !strings.Contains(r.Reason, NoVerifyNote()) || !strings.Contains(r.Reason, "verify.defaults") {
		t.Fatalf("%+v %v", r, err)
	}
	if r.Proposal == nil || r.Proposal.Verify != nil || f.checkouts != 0 || len(f.opened) != 0 {
		t.Fatalf("proposal %+v, checkouts %d, opened %d", r.Proposal, f.checkouts, len(f.opened))
	}
	// a default for another category does not help
	p.VerifyDefaults = map[string]contract.VerifySpec{"cpu_saturation": exampleDefaults["probe_misconfiguration"]}
	if r, _ := p.Handle(context.Background(), Input{Incident: "inc-1", Symptom: gitopsSymptom(), Diagnosis: gitopsDiagnosis("probe_misconfiguration", probeFix, nil)}); r.Action != ActionNone {
		t.Fatalf("%+v", r)
	}
}

// A default that cannot be expanded for this symptom (missing label) → report-only, with the error.
func TestDefaultVerifyUnexpandable(t *testing.T) {
	p, f := scopeProposer(t, exampleDefaults)
	mem := contract.FixSpec{Plugin: "gitops", Op: "set-resources", Fields: map[string]any{"limits.memory": "128Mi"}}
	r, err := p.Handle(context.Background(), Input{Incident: "inc-1", Symptom: gitopsSymptom(), Diagnosis: gitopsDiagnosis("resource_limit_misconfiguration", mem, nil)})
	if err != nil || r.Action != ActionNone || !strings.Contains(r.Reason, "无法展开") || !strings.Contains(r.Reason, "label_team") || len(f.opened) != 0 {
		t.Fatalf("%+v %v", r, err)
	}
	// label present → opens
	s := gitopsSymptom()
	s.Target.Labels = map[string]string{"team": "shop"}
	r, err = p.Handle(context.Background(), Input{Incident: "inc-2", Symptom: s, Diagnosis: gitopsDiagnosis("resource_limit_misconfiguration", mem, nil)})
	if err != nil || r.Action != ActionOpen || !strings.Contains(r.Proposal.Verify.Query, `team="shop"`) {
		t.Fatalf("%+v %v", r, err)
	}
}

// The diagnosis's own verify (a rule's) always wins over the default.
func TestRuleVerifyWins(t *testing.T) {
	p, _ := scopeProposer(t, exampleDefaults)
	own := &contract.VerifySpec{Source: "prometheus", Query: "own", Expect: "< 1", Within: "3d"}
	r, err := p.Handle(context.Background(), Input{Incident: "inc-1", Symptom: gitopsSymptom(), Diagnosis: gitopsDiagnosis("probe_misconfiguration", probeFix, own)})
	if err != nil || r.Action != ActionOpen || r.Proposal.Verify.Query != "own" {
		t.Fatalf("%+v %v", r, err)
	}
}

// A memory_leak default (only reachable from an L1 rule without its own verify) gets the mitigation
// mark for a larger memory limit, and its cause query is expanded too.
func TestDefaultVerifyMemoryLeakMitigation(t *testing.T) {
	p, _ := scopeProposer(t, exampleDefaults)
	mem := contract.FixSpec{Plugin: "gitops", Op: "set-resources", Fields: map[string]any{"limits.memory": "128Mi"}}
	d := gitopsDiagnosis("memory_leak", mem, nil)
	d.By, d.Rule = "rule", "leak-buy-time"
	r, err := p.Handle(context.Background(), Input{Incident: "inc-1", Symptom: gitopsSymptom(), Diagnosis: d})
	if err != nil || r.Action != ActionOpen {
		t.Fatalf("%+v %v", r, err)
	}
	v := r.Proposal.Verify
	if !v.Mitigation || v.Cause == nil || v.Cause.Query != `deriv(ws{namespace="storefront-prod"}[6h])` {
		t.Fatalf("verify %+v cause %+v", v, v.Cause)
	}
	if exampleDefaults["memory_leak"].Mitigation {
		t.Fatal("template modified in place")
	}
}

// Code-level conclusions never reach the forge: L3 / L4, or an issue as the fix, even with a verify spec.
func TestCodeLevelNeverOpensPR(t *testing.T) {
	issue := contract.FixSpec{Plugin: "issue", Op: "open-issue", Fields: map[string]any{"title": "堆内存泄漏", "body": "heap grows"}}
	own := &contract.VerifySpec{Source: "prometheus", Query: "own", Expect: "< 1", Within: "3d"}
	cases := []struct {
		name  string
		layer contract.Layer
		fix   contract.FixSpec
	}{
		{"L3 issue", contract.L3Code, issue},
		{"L4 issue", contract.L4Factory, issue},
		{"L3 with a gitops fix", contract.L3Code, probeFix},
		{"issue on L1", contract.L1Config, issue},
	}
	for _, noIssues := range []bool{false, true} {
		for _, tc := range cases {
			p, f := scopeProposer(t, exampleDefaults)
			p.NoIssues = noIssues
			d := gitopsDiagnosis("memory_leak", tc.fix, own)
			d.Conclusion.Layer = tc.layer
			r, err := p.Handle(context.Background(), Input{Incident: "inc-1", Symptom: gitopsSymptom(), Diagnosis: d})
			if err != nil || r.Action != ActionNone || !strings.Contains(r.Reason, "不开 PR") || f.checkouts != 0 || len(f.opened) != 0 {
				t.Fatalf("%s (noIssues %v): %+v %v", tc.name, noIssues, r, err)
			}
			if noIssues != (r.Proposal == nil) {
				t.Errorf("%s (noIssues %v): proposal kept = %v", tc.name, noIssues, r.Proposal != nil)
			}
			hasTitle := strings.Contains(r.Reason, "「堆内存泄漏」")
			if hasTitle != (!noIssues && tc.fix.Plugin == "issue") {
				t.Errorf("%s (noIssues %v): reason %q", tc.name, noIssues, r.Reason)
			}
		}
	}
}

// A category without a default of its own takes its 1.1 counterpart's, then its where's.
func TestDefaultVerifyFallsBackByAxes(t *testing.T) {
	tmpl := exampleDefaults["probe_misconfiguration"]
	for _, c := range []struct {
		cat, where string
		defaults   map[string]contract.VerifySpec
		want       bool
	}{
		{"runtime_config_value", "", map[string]contract.VerifySpec{"crash_loop_bad_config": tmpl}, true}, // 1.1 counterpart
		{"config_regression", "probe", map[string]contract.VerifySpec{"probe_misconfiguration": tmpl}, true},
		{"config_regression", "resources", map[string]contract.VerifySpec{"probe_misconfiguration": tmpl}, false},
		{"config_regression", "", map[string]contract.VerifySpec{"probe_misconfiguration": tmpl}, false},
	} {
		p := &contract.Proposal{Category: c.cat, Where: c.where, Change: probeFix}
		if err := DefaultVerify(p, gitopsSymptom(), c.defaults); err != nil || (p.Verify != nil) != c.want {
			t.Errorf("%s/%s: verify %+v %v", c.cat, c.where, p.Verify, err)
		}
	}
}
