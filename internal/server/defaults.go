package server

// Product defaults decided on 2026-12-17 (design §7.5): three switches measured in the closed loop are on by default
// wherever the facts they read are configured, and off (no error) where they are not.
//
//	action_policy.revert_only_cause     on with workload_spec (the referenced ConfigMaps / Secrets of the rendered
//	                                    workload)
//	action_policy.revert_recent_commit  on with recent_change and workload_spec (the commit, its rollout, its fields)
//	verify.revert_cause                 on with kube_state and workload_spec (the live object and the repository)
//	verify.cure                         always on (A6 switch cleanup, the same day): it only records what a resolution
//	                                    rests on and needs no facts beyond the verify query's source
//
// Written true or false (also safety_policy.revert_only_cause), the value as written wins: true without its facts
// still fails to load, as before; false turns the switch off.

// applyDefaults: the defaults above, for the switches the configuration does not write.
func (c *Config) applyDefaults() {
	c.ActionPolicy.RevertOnlyCause = resolveDefault(c.ActionPolicy.RevertOnlyCauseSet, c.ActionPolicy.RevertOnlyCause,
		c.WorkloadSpec)
	c.ActionPolicy.RevertRecentCommit = resolveDefault(c.ActionPolicy.RevertRecentCommitSet, c.ActionPolicy.RevertRecentCommit,
		c.RecentChange != nil && c.WorkloadSpec)
	c.Verify.RevertCause = resolveDefault(c.Verify.RevertCauseSet, c.Verify.RevertCause,
		c.KubeState != nil && c.WorkloadSpec)
	c.Verify.Cure = resolveDefault(c.Verify.CureSet, c.Verify.Cure, true)
}

// resolveDefault: the value as written; else on when already set in code (a Config built without YAML) or when the
// switch's facts are configured.
func resolveDefault(written *bool, set, factsConfigured bool) bool {
	if written != nil {
		return *written
	}
	return set || factsConfigured
}
