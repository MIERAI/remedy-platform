package peerdiff

import (
	"context"
	"errors"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
	"github.com/MIERAI/remedy-platform/internal/diagnose"
	"github.com/MIERAI/remedy-platform/internal/pipeline"
	"github.com/MIERAI/remedy-platform/internal/rule"
)

type failAI struct{}

func (failAI) Diagnose(context.Context, contract.Symptom) (contract.Diagnosis, error) {
	return contract.Diagnosis{}, errors.New("model called")
}

// Through the engine: the stage runs only when no rule matched and no model is configured; its resync gets the same
// stray-over-drift check as a rule's (a stray object that names the object: no resync, report-only).
func TestStageInEngine(t *testing.T) {
	set, err := rule.NewSet(nil)
	if err != nil {
		t.Fatal(err)
	}
	s := symptom()
	s.Kind = "custom"
	s.Target.Labels = map[string]string{LabelResult: "decisive", LabelKind: "env", LabelObject: "Deployment/api", LabelDeclared: "good",
		LabelAction: "resync", LabelWhere: "startup_config", LabelBad: "1", LabelGood: "1"}
	e := &diagnose.Engine{Rules: set, Stages: []pipeline.Stage{diagnose.FuncStage{N: "peer_diff", F: Stage(decide.VocabV1)}}}
	d, _, err := e.Trace(context.Background(), s)
	if err != nil || d.Rule != RuleID || d.Fix == nil || d.Fix.Op != "resync" || d.At.IsZero() {
		t.Fatalf("%+v %v", d, err)
	}
	// with a model configured the stage is not consulted
	e.Fallback = failAI{}
	if _, _, err := e.Trace(context.Background(), s); err == nil {
		t.Error("stage ran instead of the model")
	}
	e.Fallback = nil
	s.Target.Labels["remedy_k8s_stray_drives"] = "CronJob/tamper>Deployment/api"
	d, _, err = e.Trace(context.Background(), s)
	if err != nil || d.Fix != nil || !d.ReportOnly || d.Conclusion.Category != "stray_object" {
		t.Fatalf("stray over drift not applied: %+v %+v", d, d.Conclusion)
	}
}
