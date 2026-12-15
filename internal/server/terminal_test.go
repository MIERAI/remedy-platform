package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/intake"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/propose"
	"github.com/MIERAI/remedy-platform/internal/verify"
)

type fixedDiag struct{ d contract.Diagnosis }

func (f fixedDiag) Diagnose(context.Context, contract.Symptom) (contract.Diagnosis, error) {
	return f.d, nil
}

// refusingProposer refuses changes whose op/value is in refuse, opens a PR otherwise.
type refusingProposer struct {
	refuse func(c contract.FixSpec, track string) string
	calls  int
}

func (p *refusingProposer) Propose(_ context.Context, inc port.Incident) (ProposeResult, error) {
	p.calls++
	d := inc.Diagnosis
	if m := d.Mitigation; m != nil && !m.ReportOnly {
		if why := p.refuse(m.Fix, contract.TrackMitigation); why != "" {
			return ProposeResult{}, &propose.Refusal{Proposal: "mit", Track: contract.TrackMitigation, Reason: why}
		}
		return ProposeResult{Proposal: &contract.Proposal{ID: "mit", Track: contract.TrackMitigation, Change: m.Fix}, PR: &port.PR{ID: "pr-mit", State: "open"}}, nil
	}
	if d.Fix == nil {
		return ProposeResult{ReportOnly: "no fix"}, nil
	}
	if why := p.refuse(*d.Fix, ""); why != "" {
		return ProposeResult{}, &propose.Refusal{Proposal: "fix", Reason: why}
	}
	return ProposeResult{Proposal: &contract.Proposal{ID: "fix", Change: *d.Fix}, PR: &port.PR{ID: "pr-fix", State: "open"}}, nil
}

type fakeReviser struct {
	calls int
	fix   *contract.FixSpec
	mit   *contract.Mitigation
}

func (r *fakeReviser) Revise(context.Context, contract.Symptom, contract.Diagnosis, string, string) (*contract.FixSpec, *contract.Mitigation, *contract.Cost, error) {
	r.calls++
	return r.fix, r.mit, &contract.Cost{USD: 0.01, Calls: []contract.AICall{{Model: "m", Purpose: "revise", USD: 0.01}}}, nil
}

func terminalServer(t *testing.T, d contract.Diagnosis, p Proposer, rv Reviser) (*Server, *memStore, *fakeLedger) {
	t.Helper()
	st, l := newStore(), &fakeLedger{}
	s, err := New(Deps{Diagnoser: fixedDiag{d}, Proposer: p, Forge: &fakeForge{prs: map[string]port.PR{}}, Store: st, Ledger: l,
		Verifier: &verify.Verifier{Hold: verify.NewMemHold()}, Reviser: rv}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Accept(context.Background(), []contract.Symptom{{ID: "s1", Fingerprint: "f1", Kind: "crash-loop", Source: "manual", StartsAt: time.Now()}}); err != nil {
		t.Fatal(err)
	}
	return s, st, l
}

func onlyInc(t *testing.T, st *memStore) port.Incident {
	t.Helper()
	for _, i := range st.inc {
		return i
	}
	t.Fatal("no incident")
	return port.Incident{}
}

func memFix(v string) *contract.FixSpec {
	return &contract.FixSpec{Plugin: "gitops", Op: "set-resources", Fields: map[string]any{"limits.memory": v}}
}

func aiTermDiag(fix *contract.FixSpec, layer contract.Layer) contract.Diagnosis {
	return contract.Diagnosis{By: "ai", Model: "m", Conclusion: &contract.Conclusion{Category: "resource_limit_misconfiguration", Layer: layer}, Fix: fix}
}

// L1 conclusion without a fix: closed report-only at once (not an open no-fix like L0).
func TestL1WithoutFixClosesReportOnly(t *testing.T) {
	s, st, l := terminalServer(t, aiTermDiag(nil, contract.L1Config), &refusingProposer{refuse: func(contract.FixSpec, string) string { return "" }}, nil)
	if _, err := s.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	inc := onlyInc(t, st)
	if inc.State != StateReportOnly || len(l.got) != 1 || !strings.Contains(l.got[0].Note, "没有平台能落地的修法") {
		t.Fatalf("state %s outcomes %+v", inc.State, l.got)
	}
	// L0: no-fix, stays open until the symptom goes
	d := aiTermDiag(nil, contract.L0NoFix)
	s, st, _ = terminalServer(t, d, &refusingProposer{refuse: func(contract.FixSpec, string) string { return "" }}, nil)
	_, _ = s.Once(context.Background())
	if inc := onlyInc(t, st); inc.State != StateNoFix {
		t.Fatal(inc.State)
	}
}

// A refused fix is revised once (4Mi → 40Mi within the plugin's 10× bound) and then opens its PR.
func TestRefusalRevisedOnce(t *testing.T) {
	p := &refusingProposer{refuse: func(c contract.FixSpec, _ string) string {
		if c.Fields["limits.memory"] == "512Mi" {
			return "limits.memory 从 4Mi 一次加到 512Mi 超过 10 倍"
		}
		return ""
	}}
	rv := &fakeReviser{fix: memFix("40Mi")}
	s, st, _ := terminalServer(t, aiTermDiag(memFix("512Mi"), contract.L1Config), p, rv)
	if _, err := s.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	inc := onlyInc(t, st)
	if inc.State != StatePROpen || rv.calls != 1 || inc.Diagnosis.Fix.Fields["limits.memory"] != "40Mi" || !strings.Contains(inc.Diagnosis.Reason, "改了一次") {
		t.Fatalf("state %s revisions %d diag %+v", inc.State, rv.calls, inc.Diagnosis)
	}
}

// A revised change goes through the allow-list again: a revision that adds fields a human must fill is refused under
// action_policy.allow.needs_human (report-only with the policy's reason, no PR); without the allow-list it opens its PR.
func TestRevisedFixRecheckedByAllowList(t *testing.T) {
	refuse512 := func(c contract.FixSpec, _ string) string {
		if c.Fields["limits.memory"] == "512Mi" {
			return "超过 10 倍"
		}
		return ""
	}
	revised := memFix("40Mi")
	revised.NeedsHuman = []string{"limits.memory"}
	run := func(allow *decide.AllowPolicy) (port.Incident, *fakeLedger, *refusingProposer) {
		p := &refusingProposer{refuse: refuse512}
		st, l := newStore(), &fakeLedger{}
		s, err := New(Deps{Diagnoser: fixedDiag{aiTermDiag(memFix("512Mi"), contract.L1Config)}, Proposer: p,
			Forge: &fakeForge{prs: map[string]port.PR{}}, Store: st, Ledger: l, Verifier: &verify.Verifier{Hold: verify.NewMemHold()},
			Reviser: &fakeReviser{fix: revised}}, Options{Allow: allow})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Accept(context.Background(), []contract.Symptom{{ID: "s1", Fingerprint: "f1", Kind: "crash-loop", Source: "manual", StartsAt: time.Now()}}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Once(context.Background()); err != nil {
			t.Fatal(err)
		}
		return onlyInc(t, st), l, p
	}
	inc, l, p := run(&decide.AllowPolicy{NeedsHuman: true})
	if inc.State != StateReportOnly || inc.PR != nil || p.calls != 1 || inc.Diagnosis.Fix != nil || len(l.got) != 1 ||
		!strings.Contains(l.got[0].Note, "a human must fill (limits.memory)") {
		t.Fatalf("needs_human: state %s pr %+v proposals %d diag %+v outcomes %+v", inc.State, inc.PR, p.calls, inc.Diagnosis, l.got)
	}
	if inc, _, _ := run(nil); inc.State != StatePROpen {
		t.Fatalf("no allow-list: state %s", inc.State)
	}
}

// Refused again after the revision → report-only for a human, in the same pass (no retry until timeout).
func TestRefusedTwiceHandsToHuman(t *testing.T) {
	p := &refusingProposer{refuse: func(contract.FixSpec, string) string { return "超过 10 倍" }}
	rv := &fakeReviser{fix: memFix("4000Mi")}
	s, st, l := terminalServer(t, aiTermDiag(memFix("512Mi"), contract.L1Config), p, rv)
	_, _ = s.Once(context.Background())
	inc := onlyInc(t, st)
	if inc.State != StateReportOnly || rv.calls != 1 || p.calls != 2 || len(l.got) != 1 || !strings.Contains(l.got[0].Note, "交给人") {
		t.Fatalf("state %s revisions %d proposals %d outcomes %+v", inc.State, rv.calls, p.calls, l.got)
	}
	_, _ = s.Once(context.Background()) // nothing more happens
	if p.calls != 2 {
		t.Fatalf("proposed again: %d", p.calls)
	}
	// a rule's refused change: no revision, report-only at once
	d := aiTermDiag(memFix("512Mi"), contract.L1Config)
	d.By = "rule"
	rv = &fakeReviser{fix: memFix("40Mi")}
	s, st, _ = terminalServer(t, d, &refusingProposer{refuse: func(contract.FixSpec, string) string { return "no" }}, rv)
	_, _ = s.Once(context.Background())
	if inc := onlyInc(t, st); inc.State != StateReportOnly || rv.calls != 0 {
		t.Fatalf("rule: %s %d", inc.State, rv.calls)
	}
}

// A refused mitigation (no revision possible) becomes report-only and the root fix goes on.
func TestRefusedMitigationFallsBackToRoot(t *testing.T) {
	d := aiTermDiag(memFix("128Mi"), contract.L1Config)
	d.Mitigation = &contract.Mitigation{Fix: contract.FixSpec{Plugin: "gitops", Op: "rollback"}}
	p := &refusingProposer{refuse: func(c contract.FixSpec, track string) string {
		if track == contract.TrackMitigation {
			return "from 和 to 是同一个版本"
		}
		return ""
	}}
	s, st, _ := terminalServer(t, d, p, &fakeReviser{})
	_, _ = s.Once(context.Background())
	inc := onlyInc(t, st)
	if inc.State != StatePROpen || inc.PR.ID != "pr-fix" || !inc.Diagnosis.Mitigation.ReportOnly {
		t.Fatalf("state %s pr %+v mit %+v", inc.State, inc.PR, inc.Diagnosis.Mitigation)
	}
}

// An already-applied change ("changed nothing") is terminal: report-only for a human at once, no revision (a revised
// change would not help), and not retried pass after pass (it used to go through r.fail and stay diagnosed forever).
func TestNoOpApplyIsTerminalNotRetried(t *testing.T) {
	p := &noopProposer{}
	rv := &fakeReviser{fix: memFix("40Mi")}
	s, st, l := terminalServer(t, aiTermDiag(memFix("512Mi"), contract.L1Config), p, rv)
	r, err := s.Once(context.Background())
	if err != nil || len(r.Errors) != 0 {
		t.Fatalf("err %v report errors %v", err, r.Errors)
	}
	inc := onlyInc(t, st)
	if inc.State != StateReportOnly || rv.calls != 0 || len(l.got) != 1 || !strings.Contains(l.got[0].Note, "已经在仓库里") {
		t.Fatalf("state %s revisions %d outcomes %+v", inc.State, rv.calls, l.got)
	}
	_, _ = s.Once(context.Background())
	if p.calls != 1 {
		t.Fatalf("retried: %d proposals", p.calls)
	}
}

type noopProposer struct{ calls int }

func (p *noopProposer) Propose(context.Context, port.Incident) (ProposeResult, error) {
	p.calls++
	return ProposeResult{}, &propose.Refusal{Proposal: "fix", NoOp: true, Reason: i18n.T("prop.no-change")}
}

// A held child released after its root resolved, whose diagnosis leads to the proposal the root already applied,
// binds to the root's outcome: it is not applied again.
func TestHeldChildBindsToResolvedRoot(t *testing.T) {
	g := newCascadeRig(t, Options{Cascade: hold})
	ctx := context.Background()
	fix := contract.FixSpec{Plugin: "gitops", Op: "resync", Fields: map[string]any{"name": "web"}}
	diag := &contract.Diagnosis{By: "rule", Conclusion: &contract.Conclusion{Category: "config_drift", Layer: contract.L1Config}, Fix: &fix}
	s := sym("child", intake.KindAvailabilityBurn, "shop", "web", time.Minute)
	pid := propose.ProposalID("config_drift", propose.ChangedTarget(s, fix), fix)
	rootProp := &contract.Proposal{ID: pid, Category: "config_drift", Layer: contract.L1Config, Change: fix}
	rootOut := &contract.Outcome{Schema: contract.SchemaOutcome, Incident: "root", State: contract.OutcomeResolved, Proposal: pid}
	g.put(t, port.Incident{ID: "root", Symptom: sym("root", intake.KindCrashLoop, "shop", "web", 0), State: StateResolved,
		Proposal: rootProp, Outcome: rootOut, CreatedAt: t0, UpdatedAt: t0})
	s.Annotations = map[string]string{AnnotationHeldBy: "root"}
	g.put(t, port.Incident{ID: "child", Symptom: s, State: StateDiagnosed, Diagnosis: diag, CreatedAt: t0, UpdatedAt: t0})
	var r Report
	child, gerr := g.store.GetIncident(ctx, "child")
	if child == nil || child.Diagnosis == nil {
		t.Fatalf("child %+v err %v", child, gerr)
	}
	g.s.propose(ctx, &r, *child, g.clock.now())
	got, _ := g.store.GetIncident(ctx, "child")
	if len(g.prop.calls) != 0 || got.State != StateResolved || got.Outcome == nil || got.Outcome.Incident != "child" ||
		got.Outcome.State != contract.OutcomeResolved || got.Outcome.Proposal != pid || len(r.Errors) != 0 {
		t.Fatalf("calls %d out %+v errors %v", len(g.prop.calls), got.Outcome, r.Errors)
	}
	// Negative: a different proposal is not bound — it goes to the proposer.
	other := contract.FixSpec{Plugin: "gitops", Op: "resync", Fields: map[string]any{"name": "other"}}
	d2 := *diag
	d2.Fix = &other
	s2 := sym("child2", intake.KindAvailabilityBurn, "shop", "web", time.Minute)
	s2.Annotations = map[string]string{AnnotationHeldBy: "root"}
	g.put(t, port.Incident{ID: "child2", Symptom: s2, State: StateDiagnosed, Diagnosis: &d2, CreatedAt: t0, UpdatedAt: t0})
	c2, _ := g.store.GetIncident(ctx, "child2")
	g.s.propose(ctx, &r, *c2, g.clock.now())
	if len(g.prop.calls) != 1 {
		t.Fatalf("a different proposal must be applied, proposer calls %d", len(g.prop.calls))
	}
}

// The safety gate applies to every producer, not only the model: a rule (or a model-free stage) whose root fix is a
// mitigation-only op, or fills a field only a human may fill, gets no PR — report only with the policy's reason.
func TestSafetyGateRefusesAnyProducer(t *testing.T) {
	for _, fix := range []*contract.FixSpec{
		{Plugin: "gitops", Op: "rollback"},
		{Plugin: "api-factory", Op: "append-example", Fields: map[string]any{"结果": "x"}},
	} {
		d := aiTermDiag(fix, contract.L1Config)
		d.By = "rule"
		p := &refusingProposer{refuse: func(contract.FixSpec, string) string { return "" }}
		s, st, l := terminalServer(t, d, p, nil)
		if _, err := s.Once(context.Background()); err != nil {
			t.Fatal(err)
		}
		inc := onlyInc(t, st)
		if inc.State != StateReportOnly || inc.PR != nil || p.calls != 0 || len(l.got) != 1 || !strings.Contains(l.got[0].Note, "safety_policy") {
			t.Errorf("%s/%s: state %s pr %+v proposals %d outcomes %+v", fix.Plugin, fix.Op, inc.State, inc.PR, p.calls, l.got)
		}
	}
}
