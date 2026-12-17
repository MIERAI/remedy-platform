package gate

import (
	"context"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
)

type opLedger struct{ out []contract.Outcome }

func (l opLedger) RecordOutcome(context.Context, contract.Outcome, *contract.Case) (port.PR, error) {
	return port.PR{}, nil
}
func (l opLedger) Outcomes(context.Context, string, string, int) ([]contract.Outcome, error) {
	return l.out, nil
}

func TestOpPrecisionDemotes(t *testing.T) {
	o := func(state, track string) contract.Outcome {
		return contract.Outcome{Op: "gitops/set-resources", PR: "p", State: state, Track: track}
	}
	var out []contract.Outcome
	for i := 0; i < 4; i++ {
		out = append(out, o(contract.OutcomeNotEffective, ""))
	}
	g := &OpPrecision{Ledger: opLedger{out}}
	if ok, _, _ := g.AllowOp(context.Background(), "gitops/set-resources", ""); !ok {
		t.Fatal("4 samples < 5: not demoted yet")
	}
	out = append(out, o(contract.OutcomeResolved, ""), contract.Outcome{Op: "gitops/set-resources", State: contract.OutcomeReportOnly})
	g = &OpPrecision{Ledger: opLedger{append(out, o(contract.OutcomeNotEffective, ""))}}
	ok, why, _ := g.AllowOp(context.Background(), "gitops/set-resources", "")
	if ok || !strings.Contains(why, "降为只出报告") {
		t.Fatalf("1/6 effective must demote: %v %s", ok, why)
	}
	// the mitigation track is its own key: mitigated counts as effective there
	var mit []contract.Outcome
	for i := 0; i < 6; i++ {
		mit = append(mit, o(contract.OutcomeMitigated, contract.TrackMitigation))
	}
	g = &OpPrecision{Ledger: opLedger{append(out, mit...)}}
	if ok, _, _ := g.AllowOp(context.Background(), "gitops/set-resources", contract.TrackMitigation); !ok {
		t.Fatal("mitigations that mitigated: allowed")
	}
}

// A regressed fix went live and made things worse: a not-effective sample. An unknown state is not effective.
func TestOpSampleRegressedAndUnknown(t *testing.T) {
	base := contract.Outcome{Op: "gitops/rollback", PR: "pr-1"}
	for state, want := range map[string][2]bool{
		contract.OutcomeResolved:   {true, true},
		contract.OutcomeRegressed:  {false, true},
		contract.OutcomeReportOnly: {false, false},
		"some-future-state":        {false, false},
	} {
		o := base
		o.State = state
		if eff, ok := OpSample(o); eff != want[0] || ok != want[1] {
			t.Errorf("%s: effective=%v sample=%v, want %v", state, eff, ok, want)
		}
	}
}

// A regressed outcome whose revert a revert review found wrong is no sample; the review itself is none either.
func TestOpStatsWrongRevert(t *testing.T) {
	reg := contract.Outcome{Incident: "i1", Proposal: "p1", Op: "gitops/set", PR: "pr", State: contract.OutcomeRegressed}
	g := &OpPrecision{}
	if s := g.Stats([]contract.Outcome{reg}, "gitops/set", ""); s.Samples != 1 {
		t.Fatalf("%+v", s)
	}
	rev := reg
	rev.State = contract.OutcomeRevertWrong
	if s := g.Stats([]contract.Outcome{rev, reg}, "gitops/set", ""); s.Samples != 0 {
		t.Fatalf("%+v", s)
	}
	rev.State = contract.OutcomeRevertConfirmed
	if s := g.Stats([]contract.Outcome{rev, reg}, "gitops/set", ""); s.Samples != 1 || s.Effective != 0 {
		t.Fatalf("%+v", s)
	}
}
