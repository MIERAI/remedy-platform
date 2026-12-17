package verifycheck

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/verify"
)

func revertPlain() port.Incident {
	inc := cpuFixOnCrashingWorkload()
	inc.Proposal.Category, inc.Proposal.ID = "config_regression", "config_regression/worker/1"
	inc.Proposal.Change = contract.FixSpec{Plugin: "gitops", Op: "revert-change"}
	return inc
}

func revertOutcome(t *testing.T, inc port.Incident, on bool, reverted func(context.Context, port.Incident) ([]string, error)) *contract.Outcome {
	t.Helper()
	c := &clock{t: live.Add(30 * time.Second)}
	v := &verify.Verifier{Sources: reg{"prometheus": &healthSrc{}}, Hold: verify.NewMemHold(), Now: c.now, Trigger: true, Cure: true,
		RevertCause: on, Reverted: reverted}
	d := runUntilDecided(t, v, c, inc, 30*time.Second, 40)
	if d.Outcome == nil || d.Outcome.State != contract.OutcomeResolved {
		t.Fatalf("not resolved: %+v", d.Outcome)
	}
	return d.Outcome
}

// verify.revert_cause: off = as before (nothing asked); on and the commit's change gone = cause verified, cure
// cause_removed; remaining / not answerable = no claim, said in the note; other ops (a resync, a resource fix) untouched.
func TestRevertCause(t *testing.T) {
	var asked int
	gone := func(context.Context, port.Incident) ([]string, error) { asked++; return nil, nil }
	base := revertOutcome(t, revertPlain(), false, nil)
	if off := revertOutcome(t, revertPlain(), false, gone); !reflect.DeepEqual(off, base) || asked != 0 {
		t.Fatalf("off differs: %+v vs %+v (asked %d)", off, base, asked)
	}
	if slices.Contains(base.Verified, contract.VerifiedCause) || base.Cure == contract.CureCauseRemoved {
		t.Fatalf("baseline already claims the cause: %+v", base)
	}
	on := revertOutcome(t, revertPlain(), true, gone)
	if !slices.Contains(on.Verified, contract.VerifiedCause) || on.Cure != contract.CureCauseRemoved || on.Note == base.Note || asked != 1 {
		t.Fatalf("on: %+v (asked %d)", on, asked)
	}
	for name, f := range map[string]func(context.Context, port.Incident) ([]string, error){
		"remains": func(context.Context, port.Incident) ([]string, error) {
			return []string{"containers[api].imagePullPolicy: live object still has the value the commit set"}, nil
		},
		"error": func(context.Context, port.Incident) ([]string, error) { return nil, errors.New("no culprit commit") },
	} {
		o := revertOutcome(t, revertPlain(), true, f)
		if slices.Contains(o.Verified, contract.VerifiedCause) || o.Cure != base.Cure || !reflect.DeepEqual(o.Verified, base.Verified) || o.Note == base.Note {
			t.Errorf("%s: %+v", name, o)
		}
	}
	asked = 0
	for name, inc := range map[string]port.Incident{"resource fix": cpuFixOnCrashingWorkload(), "resync": resyncPlain()} {
		offOther := revertOutcome(t, inc, false, nil)
		if o := revertOutcome(t, inc, true, gone); !reflect.DeepEqual(o, offOther) || asked != 0 {
			t.Errorf("%s: %+v vs %+v (asked %d)", name, o, offOther, asked)
		}
	}
}
