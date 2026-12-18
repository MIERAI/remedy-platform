package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
	"github.com/MIERAI/remedy-platform/internal/verify"
)

const reviewedFix = "runtime_config/db/7a1"

// reviewSetup: the reverted incident (report-only after its re-diagnosis found the fix tried) and the revert incident
// the regression watch opened for it, its revert live since live.
func reviewSetup(t *testing.T, h *harness, live time.Time) (orig, rev port.Incident) {
	t.Helper()
	ctx := context.Background()
	sy := contract.Symptom{Source: "prometheus-alerts", Fingerprint: "fp-db", Labels: map[string]string{"alertname": "DBDown", "namespace": "shop"},
		Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "db", Repo: "gitops"}}
	p := &contract.Proposal{ID: reviewedFix, Category: "runtime_config", Change: contract.FixSpec{Plugin: "gitops", Op: "set"},
		Verify: &contract.VerifySpec{Source: "prometheus"}}
	from := port.Incident{ID: "inc-db", Symptom: sy, Proposal: p}
	d := verify.Decision{Outcome: &contract.Outcome{Incident: "inc-db", Proposal: reviewedFix, Category: "runtime_config", By: "ai",
		Op: "gitops/set", State: contract.OutcomeRegressed, At: live.Add(-time.Minute)},
		Regression: &verify.RegressionResult{Checked: true, Before: 0, New: []string{"KubePodCrashLooping/db"}}}
	var r Report
	h.s.openRevert(ctx, &r, from, d)
	if len(r.Opened) != 1 {
		t.Fatalf("opened %v", r.Opened)
	}
	orig = port.Incident{ID: "inc-db", Symptom: sy, State: StateReportOnly, PreviousFixes: []string{reviewedFix},
		Tried: []contract.PreviousFix{{Proposal: reviewedFix, Outcome: contract.OutcomeRegressed}}}
	if err := h.store.PutIncident(ctx, orig); err != nil {
		t.Fatal(err)
	}
	got, _ := h.store.GetIncident(ctx, r.Opened[0])
	rev = *got
	rev.State, rev.LiveAt = StateVerifying, &live
	_ = h.store.PutIncident(ctx, rev)
	return orig, rev
}

func reviewAt(t *testing.T, h *harness, at time.Time) Report {
	t.Helper()
	h.clock.t = at
	var r Report
	h.s.reviewReverts(context.Background(), &r, at)
	return r
}

// verify.revert_review: the new alert goes on after the settle period → revert-wrong recorded under its own key, the
// incident reopened with the fix out of its tried list; a second wrong revert of the same fix is recorded only.
func TestRevertReviewWrong(t *testing.T) {
	h := newHarness(t, Options{})
	h.s.d.RevertReview = &RevertReview{Settle: 5 * time.Minute}
	live := h.clock.t
	_, rev := reviewSetup(t, h, live)
	if rev.Symptom.Annotations[AnnotationRevertAlerts] != "KubePodCrashLooping/db" || !strings.Contains(rev.Symptom.Annotations[AnnotationRevertTrigger], `alertname="DBDown"`) {
		t.Fatalf("annotations %v", rev.Symptom.Annotations)
	}
	reviewAt(t, h, live.Add(time.Minute)) // notes the live time
	got, _ := h.store.GetIncident(context.Background(), rev.ID)
	got.State, got.LiveAt = StateReportOnly, nil // the revert's verification ended (the kernel forgets LiveAt)
	_ = h.store.PutIncident(context.Background(), *got)
	if !ReviewPending(*got) {
		t.Fatal("not pending")
	}
	h.prom.alerts = []prometheus.Sample{{Labels: map[string]string{"alertname": "KubePodCrashLooping", "namespace": "shop", "pod": "db-0"}, Value: 1}}
	reviewAt(t, h, live.Add(9*time.Minute)) // not due yet
	if len(h.ledger.got) != 0 {
		t.Fatalf("decided early: %+v", h.ledger.got)
	}
	reviewAt(t, h, live.Add(10*time.Minute))
	if len(h.ledger.got) != 1 {
		t.Fatalf("ledger %+v", h.ledger.got)
	}
	o := h.ledger.got[0]
	if o.State != contract.OutcomeRevertWrong || o.Incident != "inc-db" || o.Proposal != reviewedFix || o.Op != "gitops/set" || o.By != "ai" ||
		o.LedgerKey() != "inc-db.review" || !strings.Contains(o.Note, "KubePodCrashLooping/db") {
		t.Fatalf("%+v", o)
	}
	inc, _ := h.store.GetIncident(context.Background(), "inc-db")
	if inc.State != StateDiagnosing || len(inc.PreviousFixes) != 0 || inc.Tried[0].Outcome != contract.OutcomeRevertWrong {
		t.Fatalf("%+v", inc)
	}
	r2, _ := h.store.GetIncident(context.Background(), rev.ID)
	if ReviewPending(*r2) || r2.Symptom.Annotations[AnnotationRevertReview] != contract.OutcomeRevertWrong {
		t.Fatalf("%v", r2.Symptom.Annotations)
	}
	reviewAt(t, h, live.Add(20*time.Minute)) // decided once
	if len(h.ledger.got) != 1 {
		t.Fatalf("twice: %+v", h.ledger.got)
	}
	again, ok := WithFixBack(*inc, reviewedFix+"-r2")
	if ok || len(again.Tried) != 1 {
		t.Fatalf("second give-back: %v %+v", ok, again)
	}
}

// The symptom came back after the revert: wrong (the fix was working); nothing came back and the new alert stopped:
// confirmed, the incident left as it is.
func TestRevertReviewReturnedAndConfirmed(t *testing.T) {
	for _, returned := range []bool{true, false} {
		h := newHarness(t, Options{})
		h.s.d.RevertReview = &RevertReview{Settle: 5 * time.Minute}
		live := h.clock.t
		reviewSetup(t, h, live)
		if returned {
			h.prom.set("max_over_time((max(ALERTS{", fp(1))
		}
		reviewAt(t, h, live.Add(time.Minute))
		reviewAt(t, h, live.Add(10*time.Minute))
		if len(h.ledger.got) != 1 {
			t.Fatalf("%v: %+v", returned, h.ledger.got)
		}
		want, state := contract.OutcomeRevertConfirmed, StateReportOnly
		if returned {
			want, state = contract.OutcomeRevertWrong, StateDiagnosing
		}
		inc, _ := h.store.GetIncident(context.Background(), "inc-db")
		if h.ledger.got[0].State != want || inc.State != state {
			t.Fatalf("%v: %s %s (%s)", returned, h.ledger.got[0].State, inc.State, h.ledger.got[0].Note)
		}
	}
}

// Off: the revert incident carries no review annotations and nothing is reviewed.
func TestRevertReviewOff(t *testing.T) {
	h := newHarness(t, Options{})
	live := h.clock.t
	_, rev := reviewSetup(t, h, live)
	if rev.Symptom.Annotations != nil {
		t.Fatalf("annotations with the review off: %v", rev.Symptom.Annotations)
	}
	reviewAt(t, h, live.Add(time.Hour))
	if len(h.ledger.got) != 0 {
		t.Fatalf("%+v", h.ledger.got)
	}
}

// Another open incident holds the symptom: the fix is given back, the old incident stays closed.
func TestRevertReviewOtherIncident(t *testing.T) {
	h := newHarness(t, Options{})
	h.s.d.RevertReview = &RevertReview{Settle: 5 * time.Minute}
	live := h.clock.t
	orig, _ := reviewSetup(t, h, live)
	other := orig
	other.ID, other.State, other.PreviousFixes, other.Tried = "inc-db2", StateDiagnosing, nil, nil
	_ = h.store.PutIncident(context.Background(), other)
	h.prom.set("max_over_time((max(ALERTS{", fp(1))
	reviewAt(t, h, live.Add(time.Minute))
	reviewAt(t, h, live.Add(10*time.Minute))
	inc, _ := h.store.GetIncident(context.Background(), "inc-db")
	if inc.State != StateReportOnly || len(inc.PreviousFixes) != 0 || !strings.Contains(h.ledger.got[0].Note, "inc-db2") {
		t.Fatalf("%+v %s", inc, h.ledger.got[0].Note)
	}
}

// verify.revert_review needs the regression watch; on, it reaches the switch table's warning.
func TestRevertReviewConfig(t *testing.T) {
	c, err := loadYAML(t, labBase+"verify: {trigger: true, revert_review: {settle: 4m}}\n")
	if err != nil || c.Verify.RevertReview == nil || time.Duration(c.Verify.RevertReview.Settle) != 4*time.Minute {
		t.Fatalf("%v %+v", err, c)
	}
	on := false
	for _, s := range c.unverifiedOn() {
		on = on || s.Key == "verify.revert_review"
	}
	if !on {
		t.Fatal("not registered")
	}
}
