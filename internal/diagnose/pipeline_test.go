package diagnose

import (
	"context"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/pipeline"
	"github.com/MIERAI/remedy-platform/internal/source/casesrc"
)

// countingAI: a model that counts its calls.
type countingAI struct {
	d     contract.Diagnosis
	calls *atomic.Int32
}

func (c countingAI) Diagnose(context.Context, contract.Symptom) (contract.Diagnosis, error) {
	c.calls.Add(1)
	return c.d, nil
}

func stagedDiagnosis() contract.Diagnosis {
	return contract.Diagnosis{Schema: contract.SchemaDiagnosis, ID: "staged", By: "rule", Rule: "dep-localization", ReportOnly: true,
		Conclusion: &contract.Conclusion{Cause: "upstream", Category: "dependency_failure", Layer: contract.L1Config}}
}

func concludes(contract.Symptom) (contract.Diagnosis, bool) { return stagedDiagnosis(), true }

// An explicit order changes who concludes: by default a matching rule wins over a stage that would conclude; with the
// stage named before the rules, the stage concludes and the rules are not run.
func TestPipelineOrderChangesWhoConcludes(t *testing.T) {
	hit := loadCase(t, "hotspot-row-lock-flash-sale")
	e := &Engine{Rules: shipped(t), Sources: casesrc.NewSources(hit), Stages: stages(concludes), Now: fixedNow}
	d, results, err := e.Trace(context.Background(), hit.Symptom)
	if err != nil || d.Rule == "dep-localization" || d.Rule == "" || len(results) == 0 {
		t.Fatalf("default: the rule should conclude: %+v %v", d, err)
	}
	e.Pipeline = []string{"stage1", StageRules}
	d, results, err = e.Trace(context.Background(), hit.Symptom)
	if err != nil || d.ID != "staged" || results != nil {
		t.Fatalf("stage first: %+v (%d rule results) %v", d, len(results), err)
	}
	// a stage left out of the order is not run
	e.Pipeline = []string{StageRules}
	miss := loadCase(t, "hotspot-high-cpu")
	e.Sources = casesrc.NewSources(miss)
	if d, _, err := e.Trace(context.Background(), miss.Symptom); err != nil || d.Conclusion != nil || d.ID != miss.Symptom.ID+"/none" {
		t.Fatalf("rules only: %+v %v", d, err)
	}
}

// Fast system first, slow system for what is left: a model-free stage before the model saves the model call when it
// concludes; when it abstains the model is asked.
func TestPipelineStageBeforeModelSavesTheCall(t *testing.T) {
	miss := loadCase(t, "hotspot-high-cpu")
	var calls atomic.Int32
	ai := contract.Diagnosis{Schema: contract.SchemaDiagnosis, By: "ai", Conclusion: &contract.Conclusion{Cause: "x", Category: "cpu-saturation", Layer: contract.L1Config}}
	abstains := func(contract.Symptom) (contract.Diagnosis, bool) { return contract.Diagnosis{}, false }
	e := &Engine{Rules: shipped(t), Sources: casesrc.NewSources(miss), Fallback: countingAI{ai, &calls}, Stages: stages(concludes), Now: fixedNow}

	if d, err := e.Diagnose(context.Background(), miss.Symptom); err != nil || d.By != "ai" || calls.Load() != 1 {
		t.Fatalf("default: the model first: %+v %v (%d calls)", d, err, calls.Load())
	}
	e.Pipeline = []string{StageRules, "stage1", StageModel}
	calls.Store(0)
	if d, err := e.Diagnose(context.Background(), miss.Symptom); err != nil || d.ID != "staged" || calls.Load() != 0 {
		t.Fatalf("stage before the model: %+v %v (%d calls)", d, err, calls.Load())
	}
	e.Stages = stages(abstains)
	if d, err := e.Diagnose(context.Background(), miss.Symptom); err != nil || d.By != "ai" || calls.Load() != 1 {
		t.Fatalf("stage abstains, the model answers: %+v %v (%d calls)", d, err, calls.Load())
	}
}

// An unknown or repeated stage name is an error, never a silent skip.
func TestPipelineUnknownStage(t *testing.T) {
	miss := loadCase(t, "hotspot-high-cpu")
	for _, order := range [][]string{{StageRules, "nope"}, {StageRules, StageModel}, {StageRules, StageRules}} {
		e := &Engine{Rules: shipped(t), Sources: casesrc.NewSources(miss), Pipeline: order}
		if _, err := e.Diagnose(context.Background(), miss.Symptom); err == nil || !strings.Contains(err.Error(), "pipeline.diagnose") {
			t.Errorf("%v: %v", order, err)
		}
	}
}

// The default order is today's: rules, the model when there is one, then the model-free stages in their order; the
// explicit default gives the same diagnosis on every recorded case, with and without a model.
func TestPipelineDefaultIsToday(t *testing.T) {
	names := pipeline.Names(stages(concludes, concludes))
	if got := DefaultPipeline(false, stages(concludes, concludes)); !reflect.DeepEqual(got, append([]string{StageRules}, names...)) {
		t.Fatalf("no model: %v", got)
	}
	if got := DefaultPipeline(true, stages(concludes)); !reflect.DeepEqual(got, []string{StageRules, StageModel, "stage1"}) {
		t.Fatalf("model: %v", got)
	}
	cases, err := LoadCases("../../testdata/cases")
	if err != nil {
		t.Fatal(err)
	}
	ai := contract.Diagnosis{Schema: contract.SchemaDiagnosis, By: "ai", Conclusion: &contract.Conclusion{Cause: "x", Category: "cpu-saturation", Layer: contract.L1Config}}
	for _, c := range cases {
		for _, fb := range []*fakeAI{nil, {d: ai}} {
			mk := func(order []string) *Engine {
				e := &Engine{Rules: shipped(t), Sources: casesrc.NewSources(c), Stages: stages(concludes), Pipeline: order, Now: fixedNow}
				if fb != nil {
					e.Fallback = *fb
				}
				return e
			}
			implicit, err1 := mk(nil).Diagnose(context.Background(), c.Symptom)
			explicit, err2 := mk(DefaultPipeline(fb != nil, stages(concludes))).Diagnose(context.Background(), c.Symptom)
			if !reflect.DeepEqual(implicit, explicit) || (err1 == nil) != (err2 == nil) {
				t.Errorf("%s (model %v): implicit %+v %v, explicit %+v %v", c.Symptom.ID, fb != nil, implicit, err1, explicit, err2)
			}
		}
	}
}

// The conservative arbitration in the engine: two model-free stages that differ make a report-only conflict with no
// conclusion, fix, mitigation or target and both stages' causes in the reason; agreeing ones leave the first
// conclusion as it is; a rule's conclusion is final; under the default the first conclusion wins as before.
func TestPipelineConservativeArbitration(t *testing.T) {
	miss := loadCase(t, "hotspot-high-cpu")
	other := func(contract.Symptom) (contract.Diagnosis, bool) {
		d := stagedDiagnosis()
		d.ID, d.Conclusion.Cause, d.Conclusion.Category = "other", "drift", "config_drift"
		d.Fix = &contract.FixSpec{}
		return d, true
	}
	e := &Engine{Rules: shipped(t), Sources: casesrc.NewSources(miss), Stages: stages(concludes, other), Now: fixedNow}
	if d, err := e.Diagnose(context.Background(), miss.Symptom); err != nil || d.ID != "staged" {
		t.Fatalf("first: %+v %v", d, err)
	}
	e.Arbitration = pipeline.Options{Mode: pipeline.Conservative}
	d, err := e.Diagnose(context.Background(), miss.Symptom)
	if err != nil || d.ID != miss.Symptom.ID+"/conflict" || !d.ReportOnly || d.Conclusion != nil || d.Fix != nil || d.Mitigation != nil ||
		d.Target != nil || !strings.Contains(d.Reason, "stage1: upstream") || !strings.Contains(d.Reason, "stage2: drift") {
		t.Fatalf("conflict: %+v %v", d, err)
	}
	e.Stages = stages(concludes, concludes)
	if d, err := e.Diagnose(context.Background(), miss.Symptom); err != nil || !reflect.DeepEqual(d, stagedDiagnosis()) {
		t.Fatalf("agreement: the first conclusion as it is: %+v %v", d, err)
	}
	hit := loadCase(t, "hotspot-row-lock-flash-sale")
	e.Sources, e.Stages = casesrc.NewSources(hit), stages(other)
	if d, err := e.Diagnose(context.Background(), hit.Symptom); err != nil || d.Rule == "" || d.Rule == "dep-localization" || d.Conclusion == nil {
		t.Fatalf("a rule's conclusion is final: %+v %v", d, err)
	}
}
