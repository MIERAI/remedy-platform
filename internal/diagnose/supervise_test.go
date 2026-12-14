package diagnose

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/source/casesrc"
	"github.com/MIERAI/remedy-platform/internal/supervise"
)

type panicAI struct{}

func (panicAI) Diagnose(context.Context, contract.Symptom) (contract.Diagnosis, error) {
	panic("model bug")
}

type panicGate struct{}

func (panicGate) Allow(context.Context, string, contract.Layer, string) (bool, string, error) {
	panic("ledger bug")
}

type panicSource struct{}

func (panicSource) Name() string                                           { return "prometheus" }
func (panicSource) Query(context.Context, port.Query) (port.Result, error) { panic("source bug") }

type hangSource struct{ release chan struct{} }

func (hangSource) Name() string { return "prometheus" }
func (h hangSource) Query(context.Context, port.Query) (port.Result, error) {
	<-h.release
	return port.Result{}, nil
}

// Supervision in the engine (design §6.28): a crashed AI fallback abstains (no stage left: a report-only "no
// conclusion" naming it); a crashed or hung source is an error of that source (retried, as any query error); a crashed
// gate is a gate error (report only).
func TestSupervisedEngine(t *testing.T) {
	miss := loadCase(t, "hotspot-high-cpu")
	e := &Engine{Rules: shipped(t), Sources: casesrc.NewSources(miss), Fallback: panicAI{}, Now: fixedNow}
	d, err := e.Diagnose(context.Background(), miss.Symptom)
	if err != nil || d.Conclusion != nil || !d.ReportOnly || !strings.Contains(d.Reason, "model bug") {
		t.Fatalf("crashed fallback: %+v %v", d, err)
	}

	staged := contract.Diagnosis{ID: "staged", Conclusion: &contract.Conclusion{Cause: "x", Category: "dependency_failure", Layer: contract.L1Config}}
	e.ModelFreeStages = stages(func(contract.Symptom) (contract.Diagnosis, bool) { return staged, true })
	if d, err := e.Diagnose(context.Background(), miss.Symptom); err != nil || d.ID != "staged" {
		t.Fatalf("crashed fallback, then the stage: %+v %v", d, err)
	}

	e = &Engine{Rules: shipped(t), Sources: reg{panicSource{}}}
	if _, err := e.Diagnose(context.Background(), miss.Symptom); !supervise.IsFault(err) {
		t.Fatalf("crashed source: %v", err)
	}
	release := make(chan struct{})
	defer close(release)
	e = &Engine{Rules: shipped(t), Sources: reg{hangSource{release}}, Timeouts: supervise.Timeouts{supervise.Source: 20 * time.Millisecond}}
	if _, err := e.Diagnose(context.Background(), miss.Symptom); !supervise.IsFault(err) || !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("hung source: %v", err)
	}

	ai := contract.Diagnosis{Schema: contract.SchemaDiagnosis, By: "ai", Conclusion: &contract.Conclusion{Cause: "x", Category: "cpu-saturation", Layer: contract.L1Config}}
	e = &Engine{Rules: shipped(t), Sources: casesrc.NewSources(miss), Fallback: fakeAI{d: ai}, Gate: panicGate{}}
	if d, err := e.Diagnose(context.Background(), miss.Symptom); err != nil || !d.ReportOnly || !strings.Contains(d.Reason, "ledger bug") {
		t.Fatalf("crashed gate: %+v %v", d, err)
	}
}
