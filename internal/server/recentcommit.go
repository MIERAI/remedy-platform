package server

import (
	"fmt"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/recentcommit"
)

// The action_policy.revert_recent_commit switch (internal/recentcommit): the only glue between the server and the
// package — its check and its model-free stage. Off = neither exists.

// checkRecentCommit: the stage reads the repository finding (recent_change) and the commit's fields (workload_spec).
func (c *Config) checkRecentCommit() error {
	if !c.ActionPolicy.RevertRecentCommit {
		return nil
	}
	if c.RecentChange == nil || !c.WorkloadSpec {
		return fmt.Errorf("action_policy.revert_recent_commit needs recent_change and workload_spec: true (the repository commit, its rollout and the fields it changed are their facts)")
	}
	return nil
}

// recentCommitStage: the engine's model-free stage (nil with the switch off); modelFreeStages orders it last.
func (c *Config) recentCommitStage() func(contract.Symptom) (contract.Diagnosis, bool) {
	if !c.ActionPolicy.RevertRecentCommit {
		return nil
	}
	return recentcommit.Stage{Vocab: c.VocabOf(), Fixes: c.FixesOf(), Tier: c.PolicyTier(), Allow: c.AllowPolicy()}.Conclude
}
