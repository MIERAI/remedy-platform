package diagnose

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/pipeline"
	"github.com/MIERAI/remedy-platform/internal/source/casesrc"
)

// stages: fs as the engine's model-free stages stage1, stage2, ...
func stages(fs ...func(contract.Symptom) (contract.Diagnosis, bool)) []pipeline.Stage {
	out := make([]pipeline.Stage, len(fs))
	for i, f := range fs {
		out[i] = FuncStage{N: fmt.Sprintf("stage%d", i+1), F: f}
	}
	return out
}

func fixedNow() time.Time { return time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC) }

// Engine.Stages (model-free stages, dep_localization): consulted only when no rule matched and there is no fallback;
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
				return contract.Diagnosis{ID: "ignored", Reason: "why not"}, false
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
	if d := diag(&Engine{Rules: shipped(t), Sources: casesrc.NewSources(miss), Stages: stages(stage(true)), Now: fixedNow}, miss); d.ID != "staged" {
		t.Fatalf("stage not used: %+v", d)
	}
	// an abstention changes only the reason: the stage's own, named, after the rules'
	if d := diag(&Engine{Rules: shipped(t), Sources: casesrc.NewSources(miss), Stages: stages(stage(false)), Now: fixedNow}, miss); d.Reason != base.Reason+"; stage1: why not" {
		t.Fatalf("abstention reason: %q", d.Reason)
	} else if d.Reason = base.Reason; !reflect.DeepEqual(d, base) {
		t.Fatalf("abstention changed the diagnosis:\n%+v\n%+v", d, base)
	}
	// two stages: the first abstains, the second concludes; both are asked, in order
	calls = 0
	order := []string{}
	first := func(contract.Symptom) (contract.Diagnosis, bool) {
		order = append(order, "first")
		return contract.Diagnosis{ID: "no"}, false
	}
	second := func(sy contract.Symptom) (contract.Diagnosis, bool) {
		order = append(order, "second")
		return staged, true
	}
	third := func(contract.Symptom) (contract.Diagnosis, bool) {
		order = append(order, "third")
		return contract.Diagnosis{ID: "late"}, true
	}
	if d := diag(&Engine{Rules: shipped(t), Sources: casesrc.NewSources(miss), Stages: stages(first, second, third), Now: fixedNow}, miss); d.ID != "staged" || strings.Join(order, ",") != "first,second" {
		t.Fatalf("ordered stages: %+v %v", d, order)
	}
	// empty list = off
	if d := diag(&Engine{Rules: shipped(t), Sources: casesrc.NewSources(miss), Stages: stages(), Now: fixedNow}, miss); !reflect.DeepEqual(d, base) {
		t.Fatalf("empty stages changed the diagnosis: %+v", d)
	}
	// with a model configured the stage is not consulted
	calls = 0
	ai := contract.Diagnosis{Schema: contract.SchemaDiagnosis, By: "ai", Conclusion: &contract.Conclusion{Cause: "x", Category: "cpu-saturation", Layer: contract.L1Config}}
	if d := diag(&Engine{Rules: shipped(t), Sources: casesrc.NewSources(miss), Fallback: fakeAI{d: ai}, Stages: stages(stage(true))}, miss); d.By != "ai" || calls != 0 {
		t.Fatalf("stage consulted with a fallback: %+v (%d)", d, calls)
	}
	// a rule match wins
	hit := loadCase(t, "hotspot-row-lock-flash-sale")
	if d := diag(&Engine{Rules: shipped(t), Sources: casesrc.NewSources(hit), Stages: stages(stage(true))}, hit); d.Rule == "dep-localization" || calls != 0 {
		t.Fatalf("stage over a rule: %+v (%d)", d, calls)
	}
}

// Every abstaining stage leaves its reason in the "no conclusion" diagnosis, named by the stage, in the pipeline's
// order; a stage giving none says so; a crashing one names its fault.
func TestNoConclusionReasonsEveryStage(t *testing.T) {
	miss := loadCase(t, "hotspot-high-cpu")
	why := func(r string) func(contract.Symptom) (contract.Diagnosis, bool) {
		return func(contract.Symptom) (contract.Diagnosis, bool) { return contract.Diagnosis{Reason: r}, false }
	}
	boom := func(contract.Symptom) (contract.Diagnosis, bool) { panic("stage bug") }
	e := &Engine{Rules: shipped(t), Sources: casesrc.NewSources(miss), Now: fixedNow, Stages: []pipeline.Stage{
		FuncStage{N: "differential", F: why("no facts")},
		FuncStage{N: "peer_diff", F: why("no healthy peer")},
		FuncStage{N: "silent", F: why("")},
		FuncStage{N: "crash", F: boom},
		FuncStage{N: "dep_localization", F: why("verdict tie")},
	}}
	for i := 0; i < 2; i++ { // stable
		d, err := e.Diagnose(context.Background(), miss.Symptom)
		if err != nil {
			t.Fatal(err)
		}
		if d.Conclusion != nil || !d.ReportOnly {
			t.Fatalf("not a no-conclusion diagnosis: %+v", d)
		}
		parts := strings.Split(d.Reason, "; ")
		tail := parts[len(parts)-5:]
		if !strings.HasPrefix(d.Reason, "没有规则命中") || tail[0] != "differential: no facts" || tail[1] != "peer_diff: no healthy peer" ||
			tail[2] != "silent: 弃权(没有给出理由)" || !strings.HasPrefix(tail[3], "crash: 崩溃或超时, 弃权: ") || tail[4] != "dep_localization: verdict tie" {
			t.Fatalf("reason: %q", d.Reason)
		}
	}
}
