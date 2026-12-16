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

// commitBaseline: the empty commit that marks this lane's baseline, at the end of a reset.
func (r *runner) commitBaseline(ctx context.Context) error {
	r.gitMu.Lock()
	defer r.gitMu.Unlock()
	_, err := r.git(ctx, "commit", "-q", "--allow-empty", "-m", baselineMessage(r.lane.env, r.ns))
	return err
}
