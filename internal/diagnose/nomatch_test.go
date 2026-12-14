package diagnose

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/source/casesrc"
)

func fixedNow() time.Time { return time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC) }

// Engine.NoMatch (a model-free stage, dep_localization): consulted only when no rule matched and there is no fallback;
// an abstention leaves the "no conclusion" diagnosis exactly as without the stage.
func TestNoMatchStage(t *testing.T) {
	miss := loadCase(t, "hotspot-high-cpu")
	staged := contract.Diagnosis{Schema: contract.SchemaDiagnosis, ID: "staged", By: "rule", Rule: "dep-localization", ReportOnly: true,
		Conclusion: &contract.Conclusion{Cause: "upstream", Category: "dependency_failure", Layer: contract.L1Config}}
	calls := 0
	stage := func(ok bool) func(contract.Symptom) (contract.Diagnosis, bool) {
		return func(contract.Symptom) (contract.Diagnosis, bool) {
			calls++
			if !ok {
				return contract.Diagnosis{ID: "ignored"}, false
			}
			return staged, true
		}
	}
	diag := func(e *Engine, c *contract.Case) contract.Diagnosis {
		d, err := e.Diagnose(context.Background(), c.Symptom)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	base := diag(&Engine{Rules: shipped(t), Sources: casesrc.NewSources(miss), Now: fixedNow}, miss)
	if d := diag(&Engine{Rules: shipped(t), Sources: casesrc.NewSources(miss), NoMatch: stage(true), Now: fixedNow}, miss); d.ID != "staged" {
		t.Fatalf("stage not used: %+v", d)
	}
	if d := diag(&Engine{Rules: shipped(t), Sources: casesrc.NewSources(miss), NoMatch: stage(false), Now: fixedNow}, miss); !reflect.DeepEqual(d, base) {
		t.Fatalf("abstention changed the diagnosis:\n%+v\n%+v", d, base)
	}
	// with a model configured the stage is not consulted
	calls = 0
	ai := contract.Diagnosis{Schema: contract.SchemaDiagnosis, By: "ai", Conclusion: &contract.Conclusion{Cause: "x", Category: "cpu-saturation", Layer: contract.L1Config}}
	if d := diag(&Engine{Rules: shipped(t), Sources: casesrc.NewSources(miss), Fallback: fakeAI{d: ai}, NoMatch: stage(true)}, miss); d.By != "ai" || calls != 0 {
		t.Fatalf("stage consulted with a fallback: %+v (%d)", d, calls)
	}
	// a rule match wins
	hit := loadCase(t, "hotspot-row-lock-flash-sale")
	if d := diag(&Engine{Rules: shipped(t), Sources: casesrc.NewSources(hit), NoMatch: stage(true)}, hit); d.Rule == "dep-localization" || calls != 0 {
		t.Fatalf("stage over a rule: %+v (%d)", d, calls)
	}
}
