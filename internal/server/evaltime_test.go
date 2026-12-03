package server

import (
	"context"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// design §4.2「证据的时刻」: a diagnosis evaluates at the time it starts, a handed-in time is kept for the first
// diagnosis only, and a re-diagnosis looks again.
func TestEvaluationTimeSetPinnedAndRefreshed(t *testing.T) {
	h := newHarness(t, Options{})
	h.fire("FactoryHotKeySkew")
	h.once(t)
	inc := h.only(t)
	if got := contract.EvalAt(h.prop.calls[0].Symptom); !got.Equal(h.clock.t) {
		t.Fatalf("eval_at %v, want the pass time %v", got, h.clock.t)
	}
	if inc.Symptom.Annotations[contract.AnnotationEvalPinned] != "" {
		t.Fatal("an alert's symptom must not be pinned")
	}
	// not effective → re-diagnosis at the new time
	merged := h.clock.t
	pr := *inc.PR
	pr.State, pr.MergedAt = "merged", &merged
	h.forge.set(pr)
	h.once(t)
	h.once(t)
	h.clock.add(7*24*time.Hour + time.Minute)
	h.once(t)
	h.once(t)
	last := h.prop.calls[len(h.prop.calls)-1]
	if got := contract.EvalAt(last.Symptom); !got.Equal(h.clock.t) {
		t.Fatalf("re-diagnosis eval_at %v, want %v", got, h.clock.t)
	}
}

func TestHandedInEvaluationTimeIsPinned(t *testing.T) {
	h := newHarness(t, Options{})
	pin := time.Date(2026, 12, 15, 9, 30, 0, 0, time.UTC)
	sy := contract.Symptom{Schema: contract.SchemaSymptom, ID: "sym-1", Fingerprint: "fp-1", Kind: "hotkey-skew", Source: "manual",
		StartsAt: pin.Add(-5 * time.Minute), Target: contract.Target{Kind: "factory-api", API: api},
		Annotations: map[string]string{contract.AnnotationEvalAt: pin.Format(time.RFC3339)}}
	if err := h.s.Accept(context.Background(), []contract.Symptom{sy}); err != nil {
		t.Fatal(err)
	}
	h.once(t)
	if len(h.prop.calls) == 0 {
		t.Fatalf("not proposed: %+v", h.only(t))
	}
	got := h.prop.calls[0].Symptom
	if !contract.EvalAt(got).Equal(pin) || got.Annotations[contract.AnnotationEvalPinned] != "1" {
		t.Fatalf("pinned time not kept: %v", got.Annotations)
	}
}

func TestWorkloadHealthDefaultsWithTrigger(t *testing.T) {
	off, on := false, true
	for _, c := range []struct {
		v    VerifyConfig
		want bool
	}{{VerifyConfig{}, false}, {VerifyConfig{Trigger: true}, true}, {VerifyConfig{Trigger: true, WorkloadHealth: &off}, false},
		{VerifyConfig{WorkloadHealth: &on}, true}} {
		if c.v.HealthOn() != c.want {
			t.Errorf("%+v: %v", c.v, !c.want)
		}
	}
}
