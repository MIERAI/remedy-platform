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

// The ladder as data: [human] skips the mitigation rung (both tracks report only); the default is as before.
func TestRepeatLimitLadderData(t *testing.T) {
	tried := func(f contract.FixSpec, w time.Duration) int {
		if f.Op == "resync" {
			return 2
		}
		return 0
	}
	p := &RepeatLimit{Limit: 2, Window: time.Hour, Ladder: []string{RungHuman}}
	d := repeatDiag(true)
	es := p.Apply(d, tried)
	if len(es) != 1 || es[0].To != RungHuman || d.Fix != nil || !d.ReportOnly || !d.Mitigation.ReportOnly {
		t.Fatalf("ladder [human]: %+v %+v", es, d)
	}
	p.Ladder = []string{RungMitigation, RungHuman}
	d = repeatDiag(true)
	if es := p.Apply(d, tried); len(es) != 1 || es[0].To != RungMitigation || d.Mitigation.ReportOnly {
		t.Fatalf("ladder [mitigation, human]: %+v %+v", es, d)
	}
}

// The storm bound: under it nothing changes; at it both tracks are report only for a human; nothing to propose, off or
// nil = unchanged.
func TestStormStop(t *testing.T) {
	p := &RepeatLimit{Storm: RepeatBound{Limit: 3, Window: 30 * time.Minute}}
	n := 2
	opened := func(w time.Duration) int {
		if w != 30*time.Minute {
			t.Fatalf("window %s", w)
		}
		return n
	}
	d := repeatDiag(true)
	if e := p.StormStop(d, opened); e != nil || d.Fix == nil || d.Mitigation.ReportOnly {
		t.Fatalf("under: %+v %+v", e, d)
	}
	n = 3
	d = repeatDiag(true)
	e := p.StormStop(d, opened)
	if e == nil || e.Action != StormAction || e.To != RungHuman || e.Count != 3 || d.Fix != nil || !d.ReportOnly || !d.Mitigation.ReportOnly {
		t.Fatalf("at: %+v %+v", e, d)
	}
	d = repeatDiag(false)
	d.Fix, d.ReportOnly = nil, true
	if e := p.StormStop(d, opened); e != nil {
		t.Fatal("nothing to propose: stopped")
	}
	var off *RepeatLimit
	if d := repeatDiag(true); off.StormStop(d, opened) != nil || (&RepeatLimit{Limit: 2}).StormStop(d, opened) != nil || d.Fix == nil {
		t.Fatal("off changed the diagnosis")
	}
}
