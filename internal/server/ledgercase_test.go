package server

import (
	"context"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/ledger"
	"github.com/MIERAI/remedy-platform/internal/port"
)

type caseLedger struct {
	fakeLedger
	cases []*contract.Case
}

func (l *caseLedger) RecordOutcome(ctx context.Context, o contract.Outcome, c *contract.Case) (port.PR, error) {
	l.cases = append(l.cases, c)
	return l.fakeLedger.RecordOutcome(ctx, o, c)
}

// ledger.cases: the outcome goes with the stored (enriched) symptom, marked with the data class, the incident's own
// symptom untouched; off: no case, as before.
func TestLedgerCases(t *testing.T) {
	ctx := context.Background()
	st := newStore()
	sy := contract.Symptom{Schema: contract.SchemaSymptom, ID: "s1", Kind: "pod-not-ready",
		Labels:      map[string]string{"alertname": "PodNotReady", "remedy_k8s_pending": "1"},
		Annotations: map[string]string{"summary": "x"},
		Target:      contract.Target{Kind: "k8s-workload", Namespace: "zoo", Name: "api"}}
	if err := st.PutIncident(ctx, port.Incident{ID: "inc-1", Symptom: sy, State: StateResolved}); err != nil {
		t.Fatal(err)
	}
	o := contract.Outcome{Schema: contract.SchemaOutcome, Incident: "inc-1", Category: "scheduling_failure", By: "ai", State: contract.OutcomeResolved}

	off := &caseLedger{}
	(&Server{d: Deps{Store: st, Ledger: off}, o: Options{DataClass: DataSynthetic}}).record(ctx, &Report{}, o)
	if len(off.cases) != 1 || off.cases[0] != nil {
		t.Fatalf("off: %+v", off.cases)
	}

	on := &caseLedger{}
	r := &Report{}
	(&Server{d: Deps{Store: st, Ledger: on}, o: Options{LedgerCases: true, DataClass: DataSynthetic}}).record(ctx, r, o)
	if len(r.Errors) > 0 || len(on.cases) != 1 || on.cases[0] == nil {
		t.Fatalf("on: %+v %v", on.cases, r.Errors)
	}
	c := on.cases[0]
	if c.ID != "inc-1" || c.Symptom.Labels["remedy_k8s_pending"] != "1" || c.Symptom.Annotations[ledger.AnnotationDataClass] != DataSynthetic ||
		c.Symptom.Annotations["summary"] != "x" || c.Expect != (contract.CaseExpect{}) || c.Recorded == nil {
		t.Fatalf("case %+v", c)
	}
	if got, _ := st.GetIncident(ctx, "inc-1"); got.Symptom.Annotations[ledger.AnnotationDataClass] != "" {
		t.Error("the stored symptom was changed")
	}
}
