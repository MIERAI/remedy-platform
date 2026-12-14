package decide

import (
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

func repeatDiag(mit bool) *contract.Diagnosis {
	d := &contract.Diagnosis{Conclusion: &contract.Conclusion{Category: "config_drift"},
		Fix: &contract.FixSpec{Plugin: "gitops", Op: "resync"}}
	if mit {
		d.Mitigation = &contract.Mitigation{Fix: contract.FixSpec{Plugin: "gitops", Op: "rollback"}}
	}
	return d
}

// The ladder: under the limit nothing changes; a root fix at its limit escalates to a different mitigation, else to a
// human; a mitigation at its limit is report only; per-action bounds replace the default; nil = off.
func TestRepeatLimitLadder(t *testing.T) {
	p := &RepeatLimit{Limit: 2, Window: 30 * time.Minute}
	counts := map[string]int{}
	tried := func(f contract.FixSpec, w time.Duration) int { return counts[f.Plugin+"/"+f.Op] }

	counts["gitops/resync"] = 1
	d := repeatDiag(true)
	if es := p.Apply(d, tried); es != nil || d.Fix == nil || d.ReportOnly {
		t.Fatalf("under the limit: %+v %+v", es, d)
	}
	counts["gitops/resync"] = 2
	d = repeatDiag(true)
	es := p.Apply(d, tried)
	if len(es) != 1 || es[0].To != RungMitigation || es[0].Count != 2 || d.Fix != nil || !d.ReportOnly || d.Mitigation.ReportOnly {
		t.Fatalf("to mitigation: %+v %+v", es, d)
	}
	d = repeatDiag(false)
	if es := p.Apply(d, tried); len(es) != 1 || es[0].To != RungHuman || d.Fix != nil || !d.ReportOnly {
		t.Fatalf("to a human: %+v %+v", es, d)
	}
	counts["gitops/rollback"] = 5
	d = repeatDiag(true)
	es = p.Apply(d, tried)
	if len(es) != 2 || es[0].Track != contract.TrackMitigation || !d.Mitigation.ReportOnly || es[1].To != RungHuman {
		t.Fatalf("both stopped: %+v %+v", es, d)
	}
	p.Actions = map[string]RepeatBound{"gitops/resync": {Limit: 3, Window: time.Hour}, "gitops/rollback": {Limit: 9, Window: time.Hour}}
	if d := repeatDiag(false); p.Apply(d, tried) != nil || d.Fix == nil {
		t.Fatalf("per-action bound: %+v", d)
	}
	var off *RepeatLimit
	if d := repeatDiag(false); off.Apply(d, tried) != nil || d.Fix == nil {
		t.Fatal("nil policy changed the diagnosis")
	}
}
