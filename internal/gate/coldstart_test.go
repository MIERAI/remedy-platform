package gate

import (
	"context"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// The kind of each decision, with the same reason text AllowModel gives.
func TestVerdictModel(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		outs []contract.Outcome
		by   string
		lay  contract.Layer
		want Verdict
	}{
		{"rules are not gated", nil, "rule", contract.L1Config, VerdictNotGated},
		{"L3", nil, "ai", contract.L3Code, VerdictLayer},
		{"empty ledger", nil, "ai", contract.L1Config, VerdictFew},
		{"19 right", seq(19, 0), "ai", contract.L1Config, VerdictFew},
		{"open", seq(20, 0), "ai", contract.L1Config, VerdictOpen},
		{"low", seq(15, 10), "ai", contract.L1Config, VerdictLow},
		{"downgraded", append(seq(0, 3), seq(20, 0)...), "ai", contract.L1Config, VerdictDowngraded},
	} {
		g := &Accuracy{Ledger: &memLedger{outs: tc.outs}}
		v, why, err := g.VerdictModel(ctx, "cpu_saturation", tc.lay, tc.by, "")
		ok, why2, _ := g.AllowModel(ctx, "cpu_saturation", tc.lay, tc.by, "")
		if err != nil || v != tc.want || why != why2 || ok != (v == VerdictOpen || v == VerdictNotGated) {
			t.Errorf("%s: %s %q (allow %v %q) err %v, want %s", tc.name, v, why, ok, why2, err, tc.want)
		}
	}
}

// With a data class, only outcomes of that class that the lab bypass did not let through are samples; without one
// every outcome counts (as before).
func TestDataClassFilter(t *testing.T) {
	ctx := context.Background()
	var outs []contract.Outcome
	for i := 0; i < 20; i++ {
		o := oc("correct", contract.L1Config)
		switch i % 4 {
		case 0:
			o.DataClass = "synthetic"
		case 1:
			o.DataClass, o.GateBypassed = "production", true
		case 2:
			o.DataClass = "production"
		}
		outs = append(outs, o)
	}
	l := &memLedger{outs: outs}
	if v, _, _ := (&Accuracy{Ledger: l}).VerdictModel(ctx, "cpu_saturation", contract.L1Config, "ai", ""); v != VerdictOpen {
		t.Errorf("no class: %s, want open (every outcome counts)", v)
	}
	g := &Accuracy{Ledger: l, DataClass: "production"}
	v, why, _ := g.VerdictModel(ctx, "cpu_saturation", contract.L1Config, "ai", "")
	if v != VerdictFew {
		t.Errorf("production: %s %q, want few (5 own-class unbypassed samples)", v, why)
	}
	if n := countSamples(g, outs); n != 5 {
		t.Errorf("production samples %d, want 5", n)
	}
	// the mitigation gate filters the same way
	var mits []contract.Outcome
	for i := 0; i < 20; i++ {
		mits = append(mits, contract.Outcome{Track: contract.TrackMitigation, Op: "gitops/rollback", By: "ai", Human: "correct", DataClass: "synthetic"})
	}
	if ok, _, _ := (&Accuracy{Ledger: &memLedger{outs: mits}, DataClass: "production"}).AllowMitigation(ctx, "gitops/rollback", "ai"); ok {
		t.Error("mitigation: synthetic outcomes opened a production gate")
	}
}

func countSamples(g *Accuracy, outs []contract.Outcome) int {
	n := 0
	for _, o := range outs {
		if g.counts(o) {
			n++
		}
	}
	return n
}

// More than 10% of the audits disagreeing with the merge voids the category's merge labels in the gate.
func TestMergeLabelsVoid(t *testing.T) {
	ctx := context.Background()
	merge := func() contract.Outcome {
		o := oc("correct", contract.L1Config)
		o.LabelSource, o.DataClass = contract.LabelMerge, "synthetic"
		return o
	}
	audit := func(human, merge string) contract.Outcome {
		o := oc(human, contract.L1Config)
		o.LabelSource, o.MergeVerdict, o.DataClass = contract.LabelAudit, merge, "synthetic"
		return o
	}
	var outs []contract.Outcome
	for i := 0; i < 20; i++ {
		outs = append(outs, merge())
	}
	agree := append([]contract.Outcome{audit("correct", "correct")}, outs...)
	if MergeLabelsVoid(agree, "cpu_saturation") {
		t.Error("agreeing audit voided the merges")
	}
	if MergeLabelsVoid(append([]contract.Outcome{audit("", "correct")}, outs...), "cpu_saturation") {
		t.Error("an unanswered audit voided the merges")
	}
	differ := append([]contract.Outcome{audit("incorrect", "correct")}, outs...)
	if !MergeLabelsVoid(differ, "cpu_saturation") {
		t.Error("1 of 1 audits disagreeing did not void the merges")
	}
	g := &Accuracy{Ledger: &memLedger{outs: differ}, DataClass: "synthetic", AuditVoid: true}
	if v, _, _ := g.VerdictModel(ctx, "cpu_saturation", contract.L1Config, "ai", ""); v != VerdictFew {
		t.Errorf("voided: %s, want few (only the audit counts)", v)
	}
	if v, _, _ := (&Accuracy{Ledger: &memLedger{outs: differ}, DataClass: "synthetic"}).VerdictModel(ctx, "cpu_saturation", contract.L1Config, "ai", ""); v != VerdictOpen {
		t.Errorf("AuditVoid off: %s, want open (20 merges + 1 wrong audit = 20/21)", v)
	}
	// 1 of 10 = 10% is not more than 10%
	ten := []contract.Outcome{audit("incorrect", "correct")}
	for i := 0; i < 9; i++ {
		ten = append(ten, audit("correct", "correct"))
	}
	if MergeLabelsVoid(ten, "cpu_saturation") {
		t.Error("exactly 10% disagreement voided")
	}
}

func TestMergeLabel(t *testing.T) {
	at := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	wrong := func(s string) bool { return s == "诊断错" }
	for _, tc := range []struct {
		name       string
		o          contract.Outcome
		human, src string
		ok         bool
	}{
		{"merged, resolved, cause", contract.Outcome{PR: "1", MergedAt: &at, State: contract.OutcomeResolved, Verified: []string{"symptom", "cause"}}, "correct", contract.LabelMerge, true},
		{"merged, resolved, no cause", contract.Outcome{PR: "1", MergedAt: &at, State: contract.OutcomeResolved, Verified: []string{"symptom"}}, "", "", false},
		{"merged, not effective", contract.Outcome{PR: "1", MergedAt: &at, State: contract.OutcomeNotEffective}, "incorrect", contract.LabelMerge, true},
		{"merged, regressed", contract.Outcome{PR: "1", MergedAt: &at, State: contract.OutcomeRegressed}, "incorrect", contract.LabelMerge, true},
		{"merged, mitigated", contract.Outcome{PR: "1", MergedAt: &at, State: contract.OutcomeMitigated}, "", "", false},
		{"rejected, wrong", contract.Outcome{PR: "1", State: contract.OutcomeRejected, Note: "诊断错"}, "incorrect", contract.LabelReject, true},
		{"rejected, no reason", contract.Outcome{PR: "1", State: contract.OutcomeRejected, Note: "PR closed"}, "", "", false},
		{"no PR", contract.Outcome{State: contract.OutcomeReportOnly}, "", "", false},
		{"mitigation track", contract.Outcome{PR: "1", MergedAt: &at, Track: contract.TrackMitigation, State: contract.OutcomeNotEffective}, "", "", false},
	} {
		h, s, ok := MergeLabel(tc.o, wrong)
		if h != tc.human || s != tc.src || ok != tc.ok {
			t.Errorf("%s: %q %q %v, want %q %q %v", tc.name, h, s, ok, tc.human, tc.src, tc.ok)
		}
	}
	var audited []int
	for n := 1; n <= 12; n++ {
		if Audited(n) {
			audited = append(audited, n)
		}
	}
	if len(audited) != 2 || audited[0] != 5 || audited[1] != 10 {
		t.Errorf("audited %v, want [5 10]", audited)
	}
}
