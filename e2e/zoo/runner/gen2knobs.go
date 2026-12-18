package main

// The gen2 platform switches (2026-12-14) are platform defaults since 2026-12-15 (architecture v2 step 6): the
// fixes_2026_12_14 parts are always on, and the baseline is part of the zoo config (recent_change.baseline_markers in
// remedy.zoo.yaml / remedy.zoo.escalate.yaml) with the runner committing its marker (an empty commit) at the end of
// every reset: the reset's own commit and rollouts are not a recent repository change.
//
//	ZOO_GEN2_FIXES             removed: any value is an error (its parts are the default; revert_only_cause is
//	                           ZOO_REVERT_ONLY_CAUSE)
//	ZOO_REVERT_ONLY_CAUSE=on   action_policy.revert_only_cause: true (a commit that is only part of the cause or only set
//	                           up the condition is reported, not reverted); unset / off = the config as rendered

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// gen2BaselineMarker: the trailer the runner writes into its baseline commit; {namespace} = the lane's namespace (a
// gitops repository holds several lanes: each one's baseline is its own). The zoo configs name the same marker.
const gen2BaselineMarker = "Remedy-Baseline: {namespace}"

// gen2FixesRemoved: ZOO_GEN2_FIXES set at all is an error: a job that asked for a part, or for it off, would run
// with something else.
func gen2FixesRemoved(getenv func(string) string) error {
	if v := strings.TrimSpace(getenv("ZOO_GEN2_FIXES")); v != "" {
		return fmt.Errorf("ZOO_GEN2_FIXES=%q: removed 2026-12-15: its parts are platform defaults (the baseline is in the zoo configs); for revert_only_cause use ZOO_REVERT_ONLY_CAUSE=on", v)
	}
	return nil
}

// revertOnlyCauseOn: ZOO_REVERT_ONLY_CAUSE=on puts revert_only_cause: true into the config's action_policy (a block
// or one-line section, e.g. the one ZOO_ACTION_ALLOW writes), or adds a one-line section. "" / off = as rendered.
func revertOnlyCauseOn(rendered string, getenv func(string) string) (string, error) {
	return sectionKeyOn(rendered, getenv, "ZOO_REVERT_ONLY_CAUSE", "action_policy", "revert_only_cause")
}

// baselineMessage: the message of the runner's baseline commit for namespace ns.
func baselineMessage(env, ns string) string {
	return "zoo: " + env + " at baseline\n\n" + strings.ReplaceAll(gen2BaselineMarker, "{namespace}", ns)
}

// commitBaseline: the empty commit that marks this lane's baseline, at the end of a reset. It returns only once the
// clock is past the second the commit was made in: git times have a resolution of one second, and the platform cuts a
// commit "at or before" the baseline (workloadspec.cutCommit), so a scenario commit made in the same second — a skipped
// reset goes straight to the injection — would be cut as part of the baseline (round 0 step 1, 2026-12-18: every
// family A instance lost its commit fact).
func (r *runner) commitBaseline(ctx context.Context) error {
	r.gitMu.Lock()
	_, err := r.git(ctx, "commit", "-q", "--allow-empty", "-m", baselineMessage(r.lane.env, r.ns))
	r.gitMu.Unlock() // the wait below holds no lock: only this lane's next commit has to come after it
	if err != nil {
		return err
	}
	select {
	case <-time.After(untilNextSecond(time.Now())):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// untilNextSecond: the wait from now into the next whole second (a little past it, so the next commit's git time is
// strictly later than the baseline's).
func untilNextSecond(now time.Time) time.Duration {
	return now.Truncate(time.Second).Add(time.Second + 50*time.Millisecond).Sub(now)
}
