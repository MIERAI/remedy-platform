package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/admission"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/intake"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// scriptedPolicy: an admission policy that diagnoses in reverse id order, holds "held" for "first", closes "gone".
type scriptedPolicy struct{ rounds int }

func (p *scriptedPolicy) Admit(_ context.Context, _ admission.Reader, in admission.Input) ([]admission.Decision, error) {
	p.rounds++
	var out []admission.Decision
	for i := len(in.Todo) - 1; i >= 0; i-- {
		inc := in.Todo[i]
		switch inc.Symptom.ID {
		case "held":
			inc.Symptom.Annotations = map[string]string{AnnotationHeldBy: "x"}
			out = append(out, admission.Decision{Incident: inc, Action: admission.Hold, By: "x", Changed: true})
		case "gone":
			inc.State = StateResolved
			out = append(out, admission.Decision{Incident: inc, Action: admission.Close, Outcome: contract.OutcomeReportOnly, Note: "closed by policy"})
		default:
			out = append(out, admission.Decision{Incident: inc, Action: admission.Diagnose})
		}
	}
	return out, nil
}

func (p *scriptedPolicy) Release(context.Context, admission.Reader, admission.Input) ([]port.Incident, error) {
	return nil, nil
}

// The loop follows whatever admission policy it is given (Deps.Admission): its order, its holds (written), its closes
// (written with an outcome) — the cascade policy's root-first order is not built in.
func TestAdmissionPolicyPluggable(t *testing.T) {
	g := newCascadeRig(t, Options{ReportOnly: true})
	p := &scriptedPolicy{}
	g.s.d.Admission = p
	g.alert.set(
		sym("a-crash", intake.KindCrashLoop, "shop", "db", 0),
		sym("b-slo", intake.KindLatencyBurn, "shop", "web", time.Minute),
		sym("held", intake.KindLatencyBurn, "shop", "api", time.Minute),
		sym("gone", intake.KindLatencyBurn, "shop", "cart", time.Minute),
	)
	r := g.once(t)
	if got := strings.Join(g.diag.diagnosed(), ","); got != "b-slo,a-crash" {
		t.Fatalf("order %s, want the policy's (reverse), not root-first", got)
	}
	if p.rounds == 0 {
		t.Fatal("policy not asked")
	}
	if h := g.state("held"); h.State != StateOpen || h.Symptom.Annotations[AnnotationHeldBy] != "x" {
		t.Fatalf("held: %+v", h)
	}
	if c := g.state("gone"); c.State != StateResolved || c.Outcome == nil || c.Outcome.State != contract.OutcomeReportOnly || c.Outcome.Note != "closed by policy" {
		t.Fatalf("closed: %+v", c)
	}
	if !strings.Contains(strings.Join(r.Held, "|"), "→ x") || !strings.Contains(strings.Join(r.Skipped, "|"), "closed by policy") {
		t.Fatalf("report: held %v skipped %v", r.Held, r.Skipped)
	}
}
