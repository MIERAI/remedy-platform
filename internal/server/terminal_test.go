package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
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
