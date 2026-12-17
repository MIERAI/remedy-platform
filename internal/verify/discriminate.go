package verify

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// Two records about what a resolution rests on (both off by default: the outcome as before).
//
// Discriminating (verify.discriminating): a verify query that already held when the fault was detected — before the
// fix went live — tells nothing about the fix (a restart count of 0 for a fault that never restarted anything). It
// still has to hold, but it is not evidence: VerifiedSymptom is left out of Outcome.Verified and the note says so.
//
// Cure (verify.cure): whether the resolution rests on a check of the cause (CureCauseRemoved) or on pods the fix
// replaced (CureRollout: a new pod template or new pods since the fix went live, and no check of the cause): a
// rollout can clear a stale process or an overridden value whatever the fix removed, so "resolved" there does not
// say the cause was removed.

// detectedAt: when the fault was looked at, before the fix: the diagnosis's evaluation time, else the symptom's
// start; zero when neither is before the fix went live.
func detectedAt(inc port.Incident) time.Time {
	t := contract.EvalAt(inc.Symptom)
	if t.IsZero() {
		t = inc.Symptom.StartsAt
	}
	if t.IsZero() || inc.LiveAt == nil || !t.Before(*inc.LiveAt) {
		return time.Time{}
	}
	return t
}

// heldBefore: the verify query (already templated) held at detection time. ok false = not known (no time before the
// fix, the query failed or had no data): the query then counts as evidence, as without the check.
func heldBefore(ctx context.Context, src port.Source, inc port.Incident, sourceName, query, expect string) (held, ok bool, at time.Time) {
	at = detectedAt(inc)
	if at.IsZero() {
		return false, false, at
	}
	res, err := src.Query(ctx, port.Query{Source: sourceName, Expr: query, At: at, Name: "verify-baseline"})
	if err != nil || res.Value == nil {
		return false, false, at
	}
	h, _, err := Holds(res.Value, expect)
	if err != nil {
		return false, false, at
	}
	return h, true, at
}

// RolloutQuery: how many of the target's pods started at or after the fix went live (minus a minute of clock skew):
// > 0 = the fix replaced pods. Exported for docs and tests.
func RolloutQuery(ns, name string, liveAt time.Time) string {
	return fmt.Sprintf(`count(kube_pod_start_time{namespace=%q,pod=~%q} >= %d) or vector(0)`, ns, PodRegex(name), liveAt.Add(-time.Minute).Unix())
}

// cure: Outcome.Cure for a resolution. A check of the cause that held → cause_removed. Otherwise the target's pods
// started since the fix went live → rollout; when that cannot be asked (no workload target, the query failed), a fix
// of the gitops plugin on a Kubernetes workload is taken as a rollout (it edits the pod template). Otherwise "" (no
// claim either way).
func cure(ctx context.Context, src port.Source, sourceName string, inc port.Incident, causeChecked bool, now time.Time) string {
	if causeChecked {
		return contract.CureCauseRemoved
	}
	t := inc.Symptom.Target
	workload := t.Kind == "k8s-workload" && t.Namespace != "" && t.Name != ""
	gitops := inc.Proposal != nil && inc.Proposal.Change.Plugin == "gitops"
	if workload && inc.LiveAt != nil {
		res, err := src.Query(ctx, port.Query{Source: sourceName, Expr: RolloutQuery(t.Namespace, t.Name, *inc.LiveAt), At: now, Name: "verify-cure"})
		if err == nil && res.Value != nil {
			if *res.Value > 0 {
				return contract.CureRollout
			}
			return ""
		}
	}
	if workload && gitops {
		return contract.CureRollout
	}
	return ""
}

// causeGone: the cause check of a fix that names its cause in the cluster — a resync (resyncCause) or a revert-change
// (revertCause); false, "" for any other fix.
func (v *Verifier) causeGone(ctx context.Context, inc port.Incident) (bool, string) {
	if inc.Proposal != nil && inc.Proposal.Change.Op == OpRevertChange {
		return v.revertCause(ctx, inc)
	}
	return v.resyncCause(ctx, inc)
}

// OpRevertChange: the gitops op whose cause check is revertCause (the fixer's name; verify does not import fixers).
const OpRevertChange = "revert-change"

// revertCause: for a revert-change (verify.revert_cause), whether the change the culprit commit made to the workload is
// gone from the live object (every field it changed shows the value from before it again; Reverted answers with what
// remains). Off, or no Reverted: false, "". The question failing or something remaining: false, said in the note (the
// resolution stands on its other checks, as without the switch).
func (v *Verifier) revertCause(ctx context.Context, inc port.Incident) (bool, string) {
	if !v.RevertCause || v.Reverted == nil {
		return false, ""
	}
	still, err := v.Reverted(ctx, inc)
	switch {
	case err != nil:
		return false, i18n.T("vf.revert-cause-unknown", err.Error())
	case len(still) > 0:
		return false, i18n.T("vf.revert-cause-remains", strings.Join(still, "; "))
	}
	return true, i18n.T("vf.revert-cause")
}

// resyncCause: for a resync (the resync_cause part), whether the resynced object no longer differs from the repository —
// the cause the resync names is gone — and the note to add ("" = nothing to say). Not a resync, the switch off, or no
// Drifted: false, "". The question failing or the object still differing: false, said in the note (the resolution
// stands on its other checks, as without the switch).
func (v *Verifier) resyncCause(ctx context.Context, inc port.Incident) (bool, string) {
	if !v.ResyncCause || v.Drifted == nil || inc.Proposal == nil || inc.Proposal.Change.Op != "resync" {
		return false, ""
	}
	still, err := v.Drifted(ctx, inc)
	switch {
	case err != nil:
		return false, i18n.T("vf.resync-cause-unknown", err.Error())
	case len(still) > 0:
		return false, i18n.T("vf.resync-cause-remains", strings.Join(still, "; "))
	}
	return true, i18n.T("vf.resync-cause")
}

// nonDiscriminatingNote: the note of a resolution whose verify query already held at detection.
func nonDiscriminatingNote(at time.Time) string {
	return i18n.T("vf.nondiscriminating", at.UTC().Format(time.RFC3339))
}
