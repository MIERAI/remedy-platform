package gate

import (
	"context"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

func cured(cure string, verified ...string) contract.Outcome {
	return contract.Outcome{Category: "runtime_config_value", Layer: contract.L1Config, By: "ai", Human: "correct", PR: "local://x/1",
		State: contract.OutcomeResolved, Cure: cure, Verified: verified}
}

func TestAccurateStrict(t *testing.T) {
	for _, c := range []struct {
		name        string
		o           contract.Outcome
		acc, strict bool
		sample      bool
	}{
		{"rollout, no cause check", cured(contract.CureRollout, contract.VerifiedTrigger), true, false, true},
		{"rollout with a cause check", cured(contract.CureRollout, contract.VerifiedCause), true, true, true},
		{"cause removed", cured(contract.CureCauseRemoved, contract.VerifiedSymptom, contract.VerifiedCause), true, true, true},
		{"no cure recorded", cured(""), true, true, true},
		{"labeled incorrect", func() contract.Outcome { o := cured(contract.CureRollout); o.Human = "incorrect"; return o }(), false, false, true},
		{"no PR", func() contract.Outcome { o := cured(contract.CureRollout); o.PR = ""; return o }(), true, true, true},
		{"unlabeled", func() contract.Outcome { o := cured(contract.CureRollout); o.Human = ""; return o }(), false, false, false},
	} {
		a, s := Accurate(c.o)
		as, ss := AccurateStrict(c.o)
		if a != c.acc || as != c.strict || s != c.sample || ss != c.sample {
			t.Errorf("%s: Accurate %v/%v, Strict %v/%v", c.name, a, s, as, ss)
		}
	}
}

// Off: 20 rollout cures open the gate as before; on: they are samples, none accurate.
func TestGateExcludeRolloutCures(t *testing.T) {
	var outs []contract.Outcome
	for i := 0; i < 20; i++ {
		outs = append(outs, cured(contract.CureRollout, contract.VerifiedTrigger))
	}
	off := &Accuracy{Ledger: &memLedger{outs: outs}}
	if ok, why, err := off.Allow(context.Background(), "runtime_config_value", contract.L1Config, "ai"); err != nil || !ok {
		t.Fatalf("off: %v %q %v", ok, why, err)
	}
	if Compute(outs, contract.L1Config, 30) != (Stats{Samples: 20, Correct: 20, Accuracy: 1}) {
		t.Fatalf("off stats %+v", Compute(outs, contract.L1Config, 30))
	}
	on := &Accuracy{Ledger: &memLedger{outs: outs}, ExcludeRolloutCures: true}
	if ok, _, err := on.Allow(context.Background(), "runtime_config_value", contract.L1Config, "ai"); err != nil || ok {
		t.Fatalf("on: %v %v", ok, err)
	}
	if s := ComputeStrict(outs, contract.L1Config, 30); s.Samples != 20 || s.Correct != 0 {
		t.Fatalf("on stats %+v", s)
	}
}
