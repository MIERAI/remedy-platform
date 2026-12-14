package verifycheck

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/verify"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
)

func resyncRemoving() port.Incident {
	inc := cpuFixOnCrashingWorkload()
	inc.Proposal.Category, inc.Proposal.ID = "config_drift", "config_drift/user-service/1"
	inc.Proposal.Change = contract.FixSpec{Plugin: "gitops", Op: "resync", Fields: map[string]any{"kind": "Deployment", "name": "user-service", "remove": "nodeSelector"}}
	return inc
}

// An SSA applier re-applies the object and leaves the foreign nodeSelector in place: the alert clears, the field is
// still there → mitigated, not resolved. Once the field is gone → resolved, with k8s_state among what was verified.
func TestResyncFieldStillPresent(t *testing.T) {
	still := []string{"nodeSelector"}
	var asked []string
	remaining := func(_ context.Context, inc port.Incident, fields []string) ([]string, error) {
		asked = fields
		return still, nil
	}
	c := &clock{t: live.Add(30 * time.Second)}
	v := &verify.Verifier{Sources: reg{"prometheus": &healthSrc{}}, Hold: verify.NewMemHold(), Now: c.now, Trigger: true, Remaining: remaining}
	d := runUntilDecided(t, v, c, resyncRemoving(), 30*time.Second, 40)
	if d.Outcome.State != contract.OutcomeMitigated || !strings.Contains(d.Outcome.Note, "nodeSelector") || strings.Join(asked, ",") != "nodeSelector" {
		t.Fatalf("outcome %s: %s", d.Outcome.State, d.Outcome.Note)
	}
	still = nil
	c = &clock{t: live.Add(30 * time.Second)}
	v = &verify.Verifier{Sources: reg{"prometheus": &healthSrc{}}, Hold: verify.NewMemHold(), Now: c.now, Trigger: true, Remaining: remaining}
	d = runUntilDecided(t, v, c, resyncRemoving(), 30*time.Second, 40)
	if d.Outcome.State != contract.OutcomeResolved || !strings.Contains(strings.Join(d.Outcome.Verified, ","), contract.VerifiedState) {
		t.Fatalf("outcome %s %v: %s", d.Outcome.State, d.Outcome.Verified, d.Outcome.Note)
	}
}
