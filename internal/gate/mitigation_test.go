package gate

import (
	"context"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/contract"
)

var _ ai.MitigationGate = (*Accuracy)(nil)

func mit(op, human, state string) contract.Outcome {
	return contract.Outcome{Category: "bad_deployment", Layer: contract.L1Config, By: "ai", Human: human, State: state,
		PR: "pr", Track: contract.TrackMitigation, Op: op}
}

func TestAllowMitigation(t *testing.T) {
	var outs []contract.Outcome
	for i := 0; i < 19; i++ {
		outs = append(outs, mit("gitops/rollback", "correct", contract.OutcomeMitigated))
	}
	outs = append(outs, mit("gitops/rollback", "correct", contract.OutcomeNotEffective)) // diagnosis right, mitigation did not help
	outs = append(outs, mit("gitops/scale-out", "correct", contract.OutcomeMitigated))
	g := &Accuracy{Ledger: &memLedger{outs: outs}}
	ok, why, err := g.AllowMitigation(context.Background(), "gitops/rollback", "ai")
	if err != nil || !ok || !strings.Contains(why, "95%") {
		t.Fatalf("%v %s %v", ok, why, err)
	}
	// another op has its own samples
	if ok, why, _ := g.AllowMitigation(context.Background(), "gitops/scale-out", "ai"); ok || !strings.Contains(why, "样本 1 个") {
		t.Fatalf("%v %s", ok, why)
	}
	// rules are not gated
	if ok, _, _ := g.AllowMitigation(context.Background(), "gitops/scale-out", "rule"); !ok {
		t.Fatal("rule mitigation gated")
	}
	// mitigation outcomes are not samples of the root category
	g2 := &Accuracy{Ledger: &memLedger{outs: append(outs, contract.Outcome{Category: "bad_deployment", Layer: contract.L1Config, By: "ai", Human: "correct"})}}
	if ok, why, _ := g2.Allow(context.Background(), "bad_deployment", contract.L1Config, "ai"); ok || !strings.Contains(why, "样本 1 个") {
		t.Fatalf("%v %s", ok, why)
	}
}
