package verifycheck

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/verify"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
)

func resyncPlain() port.Incident {
	inc := cpuFixOnCrashingWorkload()
	inc.Proposal.Category, inc.Proposal.ID = "config_drift", "config_drift/worker/1"
	inc.Proposal.Change = contract.FixSpec{Plugin: "gitops", Op: "resync", Fields: map[string]any{"kind": "Deployment", "name": "worker"}}
	return inc
}

func resyncOutcome(t *testing.T, inc port.Incident, on bool, drifted func(context.Context, port.Incident) ([]string, error)) *contract.Outcome {
	t.Helper()
	c := &clock{t: live.Add(30 * time.Second)}
	v := &verify.Verifier{Sources: reg{"prometheus": &healthSrc{}}, Hold: verify.NewMemHold(), Now: c.now, Trigger: true, Cure: true,
		ResyncCause: on, Drifted: drifted}
	d := runUntilDecided(t, v, c, inc, 30*time.Second, 40)
	if d.Outcome == nil || d.Outcome.State != contract.OutcomeResolved {
		t.Fatalf("not resolved: %+v", d.Outcome)
	}
	return d.Outcome
}

func TestResyncCause(t *testing.T) {
	var asked int
	gone := func(_ context.Context, inc port.Incident) ([]string, error) { asked++; return nil, nil }
	base := resyncOutcome(t, resyncPlain(), false, nil)
	// off (even with Drifted wired): byte for byte as before, nothing asked
	if off := resyncOutcome(t, resyncPlain(), false, gone); !reflect.DeepEqual(off, base) || asked != 0 {
		t.Fatalf("off differs: %+v vs %+v (asked %d)", off, base, asked)
	}
	if slices.Contains(base.Verified, contract.VerifiedCause) || base.Cure == contract.CureCauseRemoved {
		t.Fatalf("baseline already claims the cause: %+v", base)
	}
	// on, the drift gone: cause verified, cure cause_removed
	on := resyncOutcome(t, resyncPlain(), true, gone)
	if !slices.Contains(on.Verified, contract.VerifiedCause) || on.Cure != contract.CureCauseRemoved || on.Note == base.Note || asked != 1 {
		t.Fatalf("on: %+v (asked %d)", on, asked)
	}
	// on, the object still differs / cannot be asked: no claim, the rest as before, said in the note
	for name, f := range map[string]func(context.Context, port.Incident) ([]string, error){
		"remains": func(context.Context, port.Incident) ([]string, error) { return []string{"replicas 0 (desired 2)"}, nil },
		"error":   func(context.Context, port.Incident) ([]string, error) { return nil, errors.New("forbidden") },
	} {
		o := resyncOutcome(t, resyncPlain(), true, f)
		if slices.Contains(o.Verified, contract.VerifiedCause) || o.Cure != base.Cure || !reflect.DeepEqual(o.Verified, base.Verified) || o.Note == base.Note {
			t.Errorf("%s: %+v", name, o)
		}
	}
	// on, not a resync: not asked, as before
	asked = 0
	other := cpuFixOnCrashingWorkload()
	offOther := resyncOutcome(t, cpuFixOnCrashingWorkload(), false, nil)
	if o := resyncOutcome(t, other, true, gone); !reflect.DeepEqual(o, offOther) || asked != 0 {
		t.Errorf("not a resync: %+v vs %+v (asked %d)", o, offOther, asked)
	}
}
