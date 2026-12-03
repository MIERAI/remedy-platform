package gate

import (
	"context"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/diagnose"
	"github.com/MIERAI/remedy-platform/internal/port"
)

var (
	_ diagnose.Gate = (*Accuracy)(nil)
	_ ai.Gate       = (*Accuracy)(nil)
)

type memLedger struct{ outs []contract.Outcome } // most recent first

func (m *memLedger) RecordOutcome(context.Context, contract.Outcome, *contract.Case) (port.PR, error) {
	return port.PR{}, nil
}
func (m *memLedger) Outcomes(_ context.Context, cat, by string, limit int) ([]contract.Outcome, error) {
	var out []contract.Outcome
	for _, o := range m.outs {
		if (cat == "" || o.Category == cat) && (by == "" || o.By == by) && (limit <= 0 || len(out) < limit) {
			out = append(out, o)
		}
	}
	return out, nil
}

func oc(human string, layer contract.Layer) contract.Outcome {
	return contract.Outcome{Category: "cpu_saturation", Layer: layer, By: "ai", Human: human, State: contract.OutcomeReportOnly}
}

func seq(correct, incorrect int) []contract.Outcome {
	var out []contract.Outcome
	for i := 0; i < incorrect; i++ {
		out = append(out, oc("incorrect", contract.L1Config))
	}
	for i := 0; i < correct; i++ {
		out = append(out, oc("correct", contract.L1Config))
	}
	return out
}

func allow(t *testing.T, outs []contract.Outcome) (bool, string) {
	t.Helper()
	g := &Accuracy{Ledger: &memLedger{outs}}
	ok, why, err := g.Allow(context.Background(), "cpu_saturation", contract.L1Config, "ai")
	if err != nil {
		t.Fatal(err)
	}
	return ok, why
}

func TestThresholds(t *testing.T) {
	cases := []struct {
		name string
		outs []contract.Outcome
		want bool
		why  string
	}{
		{"no samples", nil, false, "不足 20"},
		{"19 correct", seq(19, 0), false, "不足 20"},
		{"20 correct", seq(20, 0), true, "达到门槛"},
		{"18/20 = 90%", seq(18, 2), true, "90%"},
		{"17/20 = 85%", seq(17, 3), false, "低于 90%"},
		{"27/30", seq(27, 3), true, ""},
		// only the last 30 count: 3 recent errors + 27 correct inside the window, older errors ignored
		{"window", append(seq(27, 3), seq(0, 10)...), true, ""},
	}
	for _, c := range cases {
		ok, why := allow(t, c.outs)
		if ok != c.want || !strings.Contains(why, c.why) {
			t.Errorf("%s: ok=%v why=%q", c.name, ok, why)
		}
	}
}

func TestAutomaticDowngrade(t *testing.T) {
	// 18/20 was open; one more incorrect outcome (most recent) → 18/21 = 85.7% → report-only.
	outs := append([]contract.Outcome{oc("incorrect", contract.L1Config)}, seq(18, 2)...)
	ok, why := allow(t, outs)
	if ok || !strings.Contains(why, "自动退回") {
		t.Fatalf("ok=%v why=%q", ok, why)
	}
}

func TestSampleDefinition(t *testing.T) {
	// unlabeled outcomes are not samples
	outs := seq(20, 0)
	for i := 0; i < 5; i++ {
		outs = append([]contract.Outcome{oc("unknown", contract.L1Config), oc("", contract.L1Config)}, outs...)
	}
	if ok, _ := allow(t, outs); !ok {
		t.Error("unlabeled outcomes must not count")
	}
	// confirmed diagnosis whose PR did not resolve the symptom is inaccurate
	bad := oc("correct", contract.L1Config)
	bad.PR, bad.State = "pr-1", contract.OutcomeNotEffective
	good := oc("correct", contract.L1Config)
	good.PR, good.State = "pr-2", contract.OutcomeResolved
	if a, s := Accurate(bad); a || !s {
		t.Error("not-effective PR counted as accurate")
	}
	if a, s := Accurate(good); !a || !s {
		t.Error("resolved PR not accurate")
	}
	// other layers of the same category are separate
	outs = append(seq(0, 0), make([]contract.Outcome, 0)...)
	for i := 0; i < 25; i++ {
		outs = append(outs, oc("correct", contract.L2Spec))
	}
	if ok, why := allow(t, outs); ok || !strings.Contains(why, "样本 0") {
		t.Errorf("layer mixing: %v %q", ok, why)
	}
}

func TestNonAIAndHighLayers(t *testing.T) {
	g := &Accuracy{Ledger: &memLedger{}}
	if ok, _, _ := g.Allow(context.Background(), "hotspot", contract.L2Spec, "rule"); !ok {
		t.Error("rule diagnoses are not gated")
	}
	ok, why, _ := (&Accuracy{Ledger: &memLedger{seq(30, 0)}}).Allow(context.Background(), "cpu_saturation", contract.L3Code, "ai")
	if ok || !strings.Contains(why, "L3") {
		t.Errorf("L3: %v %q", ok, why)
	}
}
