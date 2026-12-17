package server

import (
	"fmt"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
)

// The parts of the former fixes_2026_12_14 group (design §6.24, §6.14–§6.16) are always on since 2026-12-15
// (architecture v2 step 6); each runs where the config has what it reads, and is a no-op otherwise:
//
//	origin            a rollout is also read from the pod template when no new pod started (with recent_change); the
//	                  scheduling place's fix surface has every pod spec field the scheduler reads (axisrules.Fixes.Origin)
//	stray_over_drift  a stray object that names a drifted object in what it runs wins over the drift: no resync of it,
//	                  the rule engine reports the stray object (with kube_state and workload_spec)
//	drift_memory      a drift seen shortly before on an object restored after the symptom started still counts as the
//	                  drift finding an out_of_band origin needs (with kube_state and workload_spec)
//	stray_cluster     kube_state also looks outside the namespace (kubestate/cluster.go): foreign workloads of other
//	                  namespaces that take the capacity the namespace's Pending pods need, cluster-level admission objects
//	                  written shortly before that apply to the namespace; read-only get -A (with kube_state)
//	upstream_facts    the change facts (repository commit + rollout) of the workloads the target depends on
//	                  (context/upstream); decide keeps a gitops_change backed by them but never reverts the target for
//	                  it (with recent_change and workload_spec)
//	resync_cause      a resolved resync whose object no longer differs from the repository records a check of the cause
//	                  (verified cause; cure cause_removed with verify.cure) (with kube_state and workload_spec)
//
// revert_only_cause: action_policy.revert_only_cause (tier.go), on by default with workload_spec (defaults.go);
// revert_network_fields stays opt-in.

// FixesOf: the switches as decide reads them.
func (c *Config) FixesOf() axisrules.Fixes {
	return axisrules.Fixes{Origin: true, StrayOverDrift: true, DriftMemory: true, RevertOnlyCause: c.ActionPolicy.RevertOnlyCause,
		RevertNetworkFields: c.ActionPolicy.RevertNetworkFields,
		RevertUpstream:      c.ActionPolicy.RevertUpstream}
}

// driftParts: stray_over_drift, drift_memory and resync_cause have the drift check they read (kube_state compares with
// the rendered repository).
func (c *Config) driftParts() bool { return c.KubeState != nil && c.WorkloadSpec }

// checkFixParts: revert_only_cause has the workload spec; baseline markers need the workload spec.
func (c *Config) checkFixParts() error {
	if c.ActionPolicy.RevertOnlyCause && !c.WorkloadSpec {
		return fmt.Errorf("action_policy.revert_only_cause needs workload_spec: true (whether the commit only set up the condition is checked against the ConfigMaps / Secrets the rendered workload references)")
	}
	if rc := c.RecentChange; rc != nil && len(rc.BaselineMarkers) > 0 {
		if !c.WorkloadSpec {
			return fmt.Errorf("recent_change.baseline_markers needs workload_spec: true (the markers are read from the gitops repository's history)")
		}
		for _, m := range rc.BaselineMarkers {
			if strings.TrimSpace(m) == "" || strings.ContainsAny(m, "\n\r") {
				return fmt.Errorf("recent_change.baseline_markers: %q is not a one-line marker", m)
			}
		}
	}
	return nil
}
