package main

import (
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// Replays pin the evaluation time: an old fixture (no eval_at in its symptom) gets the live diagnosis time, a new
// one keeps its own; the pin marker of the live store is not carried over (the server sets it on intake).
func TestReplayPinsEvaluationTime(t *testing.T) {
	live := time.Date(2026, 12, 3, 5, 58, 0, 0, time.UTC)
	old := FixtureIncident{EvalAt: live, Symptom: contract.Symptom{StartsAt: live.Add(-5 * time.Minute)}}
	if got := contract.EvalAt(pinnedSymptom(old)); !got.Equal(live) {
		t.Fatalf("old fixture eval_at %v", got)
	}
	own := live.Add(-3 * time.Minute)
	nu := FixtureIncident{EvalAt: live, Symptom: contract.Symptom{Annotations: map[string]string{
		contract.AnnotationEvalAt: own.Format(time.RFC3339), contract.AnnotationEvalPinned: "1"}}}
	sy := pinnedSymptom(nu)
	if !contract.EvalAt(sy).Equal(own) || !evalAt(nu).Equal(own) || sy.Annotations[contract.AnnotationEvalPinned] != "" {
		t.Fatalf("new fixture %v", sy.Annotations)
	}
	if nu.Symptom.Annotations[contract.AnnotationEvalPinned] != "1" {
		t.Fatal("fixture modified in place")
	}
}
