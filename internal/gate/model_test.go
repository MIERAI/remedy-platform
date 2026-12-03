package gate

import (
	"context"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/contract"
)

var (
	_ ai.ModelGate           = (*Accuracy)(nil)
	_ ai.ModelMitigationGate = (*Accuracy)(nil)
)

// The samples of a primary model and of its escalation model never mix (design §5): 20 correct
// samples of the escalation model open the gate for it, not for the primary, and the other way round.
func TestAllowModelSeparatesModels(t *testing.T) {
	var outs []contract.Outcome
	for i := 0; i < 20; i++ {
		o := oc("correct", contract.L1Config)
		o.Model = "claude-sonnet-5-5"
		outs = append(outs, o)
	}
	for i := 0; i < 3; i++ {
		o := oc("incorrect", contract.L1Config)
		o.Model = "qwen3.6:35b"
		outs = append(outs, o)
	}
	g := &Accuracy{Ledger: &memLedger{outs}}
	ctx := context.Background()
	ok, why, err := g.AllowModel(ctx, "cpu_saturation", contract.L1Config, "ai", "claude-sonnet-5-5")
	if err != nil || !ok || !strings.Contains(why, "模型 claude-sonnet-5-5") {
		t.Fatalf("escalation model: %v %s %v", ok, why, err)
	}
	if ok, why, _ := g.AllowModel(ctx, "cpu_saturation", contract.L1Config, "ai", "qwen3.6:35b"); ok || !strings.Contains(why, "样本 3 个") {
		t.Fatalf("primary model: %v %s", ok, why)
	}
	// a model without samples, and old outcomes without a model, do not count for a named model
	old := oc("correct", contract.L1Config)
	g.Ledger = &memLedger{append(outs, old)}
	if ok, why, _ := g.AllowModel(ctx, "cpu_saturation", contract.L1Config, "ai", "other"); ok || !strings.Contains(why, "样本 0 个") {
		t.Fatalf("other model: %v %s", ok, why)
	}
	// mitigation samples are keyed the same way
	var ms []contract.Outcome
	for i := 0; i < 20; i++ {
		m := mit("gitops/rollback", "correct", contract.OutcomeMitigated)
		m.Model = "claude-sonnet-5-5"
		ms = append(ms, m)
	}
	g = &Accuracy{Ledger: &memLedger{ms}}
	if ok, _, _ := g.AllowMitigationModel(ctx, "gitops/rollback", "ai", "claude-sonnet-5-5"); !ok {
		t.Fatal("mitigation: escalation model refused")
	}
	if ok, _, _ := g.AllowMitigationModel(ctx, "gitops/rollback", "ai", "qwen3.6:35b"); ok {
		t.Fatal("mitigation: primary model allowed on the escalation model's samples")
	}
	// through the ai helper: the diagnosis's model is the key
	d := &contract.Diagnosis{By: "ai", Model: "qwen3.6:35b", Conclusion: &contract.Conclusion{Category: "cpu_saturation", Layer: contract.L1Config}}
	g = &Accuracy{Ledger: &memLedger{outs}}
	if ok, _, _ := ai.AllowDiagnosis(ctx, g, d); ok {
		t.Fatal("AllowDiagnosis ignored the model")
	}
	d.Model = "claude-sonnet-5-5"
	if ok, _, _ := ai.AllowDiagnosis(ctx, g, d); !ok {
		t.Fatal("AllowDiagnosis: escalation model refused")
	}
}
