package server

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/propose"
)

// openForge: fakeForge that can open PRs (Checkout gives an empty dir; the fixer is a fake).
type openForge struct {
	*fakeForge
	t         *testing.T
	checkouts int
	n         int
}

func (f *openForge) Checkout(context.Context, string) (string, error) {
	f.checkouts++
	return f.t.TempDir(), nil
}
func (f *openForge) Open(_ context.Context, repo, branch, _, _, _ string) (port.PR, error) {
	f.n++
	pr := port.PR{ID: fmt.Sprint(f.n), Repo: repo, Branch: branch, State: "open", URL: fmt.Sprintf("local://%s/%d", repo, f.n)}
	f.set(pr)
	return pr, nil
}

type okFixer struct{}

func (okFixer) Capabilities(context.Context, string) ([]string, error) { return nil, nil }
func (okFixer) Apply(context.Context, string, string, contract.Target, contract.FixSpec) (contract.PluginResponse, error) {
	return contract.PluginResponse{Schema: contract.SchemaPlugin, OK: true, Summary: "ok"}, nil
}

// aiDiag: an AI diagnosis that passed the gate (the stub stands in for engine + AI + gate).
type aiDiag struct {
	category string
	layer    contract.Layer
	fix      contract.FixSpec
}

func (a aiDiag) Diagnose(_ context.Context, s contract.Symptom) (contract.Diagnosis, error) {
	v := 3.0
	f := a.fix
	return contract.Diagnosis{Schema: contract.SchemaDiagnosis, ID: "diag-" + s.ID, Symptom: s.ID, By: "ai", Model: "m",
		Hypotheses: []contract.Hypothesis{{Statement: "x", Accepted: true, Claims: []contract.Claim{{Evidence: contract.Evidence{
			Name: "restarts_1h", Source: "prometheus", Query: "restarts", Value: &v}, Rechecked: true, Holds: true}}}},
		Conclusion: &contract.Conclusion{Cause: "liveness 太严", Category: a.category, Layer: a.layer, Confidence: 0.9},
		Fix:        &f, At: s.StartsAt}, nil
}

var probeDefaults = map[string]contract.VerifySpec{"probe_misconfiguration": {Source: "prometheus",
	Query:  `sum(increase(kube_pod_container_status_restarts_total{namespace="$namespace",pod=~"$name-.*"}[1h])) or vector(0)`,
	Expect: "== 0", Within: "3d", Hold: "6h"}}

// scopeHarness: the PR-mode loop with the real proposer (propose policies + scope guard) over fakes.
func scopeHarness(t *testing.T, d port.Diagnoser, defaults map[string]contract.VerifySpec) (*harness, *openForge) {
	h := newHarness(t, Options{})
	f := &openForge{fakeForge: h.forge, t: t}
	h.s.d.Diagnoser, h.s.d.Forge = d, f
	h.s.d.Proposer = &ProposeAdapter{P: &propose.Proposer{Store: h.store, Forge: f, Fixer: okFixer{}, VerifyDefaults: defaults, Now: h.clock.now}}
	return h, f
}

var probeFix = contract.FixSpec{Plugin: "gitops", Op: "set-probe", Fields: map[string]any{"probe": "liveness", "failure_threshold": 5.0}}

// The gap of NEXT.md 15: an AI-diagnosed gitops fix used to sit in `merged` ("no verify spec"). With a
// per-category default it opens a PR, verifies after the merge and resolves.
func TestAIProposalWithDefaultVerifyResolves(t *testing.T) {
	h, f := scopeHarness(t, aiDiag{"probe_misconfiguration", contract.L1Config, probeFix}, probeDefaults)
	h.fire("FactoryHotKeySkew")
	if r := h.once(t); len(r.PRs) != 1 || len(r.Errors) != 0 {
		t.Fatalf("pass 1: %+v", r)
	}
	inc := h.only(t)
	if inc.State != StatePROpen || inc.Proposal == nil || inc.Proposal.Verify == nil ||
		!strings.Contains(inc.Proposal.Verify.Query, `{namespace="remedy-lab",pod=~"inventory-.*"}`) {
		t.Fatalf("%s %+v", inc.State, inc.Proposal)
	}
	merged := h.clock.t
	pr := *inc.PR
	pr.State, pr.MergedAt = "merged", &merged
	f.set(pr)
	h.prom.set("kube_pod_container_status_restarts_total", fp(0))
	h.once(t) // merged (live at merge)
	h.once(t) // verifying
	if inc = h.only(t); inc.State != StateVerifying {
		t.Fatalf("want verifying, got %s", inc.State)
	}
	h.clock.add(6*time.Hour + time.Minute)
	r := h.once(t)
	inc = h.only(t)
	if inc.State != StateResolved || len(r.Errors) != 0 || len(h.ledger.got) != 1 || h.ledger.got[0].State != contract.OutcomeResolved || h.ledger.got[0].By != "ai" {
		t.Fatalf("want resolved: %s %v %+v", inc.State, r.Errors, h.ledger.got)
	}
}

// Without a verify spec for the category the loop ends report-only, never touching the forge.
func TestAIProposalWithoutVerifyIsReportOnly(t *testing.T) {
	h, f := scopeHarness(t, aiDiag{"probe_misconfiguration", contract.L1Config, probeFix}, nil)
	h.fire("FactoryHotKeySkew")
	r := h.once(t)
	inc := h.only(t)
	if inc.State != StateReportOnly || len(r.PRs) != 0 || f.checkouts != 0 || f.n != 0 {
		t.Fatalf("%s PRs %v checkouts %d", inc.State, r.PRs, f.checkouts)
	}
	if len(h.ledger.got) != 1 || h.ledger.got[0].State != contract.OutcomeReportOnly || !strings.Contains(h.ledger.got[0].Note, propose.NoVerifyNote()) {
		t.Fatalf("ledger %+v", h.ledger.got)
	}
	if inc.Proposal == nil || inc.Proposal.Category != "probe_misconfiguration" {
		t.Fatalf("proposal not kept for the record: %+v", inc.Proposal)
	}
}

// An L3 (code) conclusion with an issue as its fix is report-only even with every verify default set.
func TestCodeLevelConclusionIsReportOnly(t *testing.T) {
	issue := contract.FixSpec{Plugin: "issue", Op: "open-issue", Fields: map[string]any{"title": "堆内存泄漏"}}
	defaults := map[string]contract.VerifySpec{"memory_leak": probeDefaults["probe_misconfiguration"]}
	h, f := scopeHarness(t, aiDiag{"memory_leak", contract.L3Code, issue}, defaults)
	h.fire("FactoryHotKeySkew")
	h.once(t)
	inc := h.only(t)
	if inc.State != StateReportOnly || f.checkouts != 0 || f.n != 0 || !strings.Contains(h.ledger.got[0].Note, "不开 PR") {
		t.Fatalf("%s checkouts %d ledger %+v", inc.State, f.checkouts, h.ledger.got)
	}
}

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "remedy.yaml")
	if err := os.WriteFile(p, []byte(withMode("sources: {prometheus: {type: prometheus, url: http://p}}\n"+body)), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestScopeConfig(t *testing.T) {
	c, err := LoadConfig(writeConfig(t, `
lab: true
data_class: synthetic
verify:
  hold: 5m
  defaults:
    probe_misconfiguration: {source: prometheus, query: 'r{namespace="$namespace"}[1h]', expect: '== 0', within: 3d, hold: 6h}
propose: {issues: false}
`))
	if err != nil {
		t.Fatal(err)
	}
	if time.Duration(c.Verify.Hold) != 5*time.Minute || c.Verify.Defaults["probe_misconfiguration"].Hold != "6h" || c.Propose.IssuesOn() {
		t.Fatalf("%+v %+v", c.Verify, c.Propose)
	}
	w := DefaultWiring()
	pr, err := w.Proposer(c, newStore(), &fakeForge{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if pp := pr.(*ProposeAdapter).P; !pp.NoIssues || pp.VerifyDefaults["probe_misconfiguration"].Expect != "== 0" {
		t.Fatalf("wiring %+v", pp)
	}

	bad := map[string]string{
		"unknown category": `verify: {defaults: {probe_misconfig: {source: prometheus, query: q, expect: '== 0', within: 3d}}}`,
		"window":           `verify: {defaults: {probe_misconfiguration: {source: prometheus, query: 'r[1h]', expect: '== 0', within: 6h, hold: 6h}}}`,
		"source":           `verify: {defaults: {probe_misconfiguration: {source: loki, query: q, expect: '== 0', within: 3d}}}`,
		"template":         `verify: {defaults: {probe_misconfiguration: {source: prometheus, query: 'r{ns="$nmspace"}', expect: '== 0', within: 3d}}}`,
		"expect":           `verify: {defaults: {probe_misconfiguration: {source: prometheus, query: q, expect: zero, within: 3d}}}`,
	}
	want := map[string]string{"unknown category": "unknown category", "window": "must be longer", "source": `source "loki"`, "template": "$nmspace", "expect": "expect"}
	for name, body := range bad {
		if _, err := LoadConfig(writeConfig(t, body+"\n")); err == nil || !strings.Contains(err.Error(), want[name]) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestExampleConfigScope(t *testing.T) {
	c, err := LoadConfig("../../deploy/remedy.pr.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, cat := range []string{"probe_misconfiguration", "resource_limit_misconfiguration", "cpu_saturation",
		// the places a revert-change reaches without a template fix of its own
		"image_config_error", "scheduling_failure", "observability_gap"} {
		if _, ok := c.Verify.Defaults[cat]; !ok {
			t.Errorf("example has no verify default for %s", cat)
		}
	}
	if !c.Propose.IssuesOn() {
		t.Error("example turns issues off")
	}
}
