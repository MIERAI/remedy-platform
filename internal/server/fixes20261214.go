package server

import (
	"fmt"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
)

// Fixes20261214Config: remedy.yaml fixes_2026_12_14 — switches against platform-side mechanisms that turned correct
// conclusions into wrong actions (design §6.24). Each is off by default; with all off (or the section absent)
// everything is byte for byte as before.
//
//	origin            a rollout is also read from the pod template when no new pod started; the scheduling place's fix
//	                  surface has every pod spec field the scheduler reads; the referenced-configuration check overrides
//	                  the origin only when a workload commit can explain the place (axisrules.Fixes.Origin)
//	stray_over_drift  a stray object that names a drifted object in what it runs wins over the drift: no resync of it,
//	                  the rule engine reports the stray object (needs kube_state and workload_spec)
//	drift_memory      a drift seen shortly before on an object restored after the symptom started still counts as the
//	                  drift finding an out_of_band origin needs (needs kube_state and workload_spec)
//	stray_cluster     kube_state also looks outside the namespace (kubestate/cluster.go): foreign workloads of other
//	                  namespaces that take the capacity the namespace's Pending pods need, cluster-level admission objects
//	                  written shortly before that apply to the namespace; read-only get -A (needs kube_state)
//	upstream_facts    the change facts (repository commit + rollout) of the workloads the target depends on
//	                  (context/upstream); decide keeps a gitops_change backed by them but never reverts the target for
//	                  it (needs workload_spec and recent_change)
//	revert_only_cause a revert of the repository commit is the action only when it removes just the cause: a commit
//	                  with fault-related changes outside the place's fix surface (a whole container for a per-container
//	                  place) or one that only set up the condition (referenced configuration written outside the
//	                  repository) is reported (axisrules.Fixes.RevertOnlyCause; the origin is unchanged). On, it also
//	                  runs the referenced-configuration check for the second case (labels only; needs workload_spec)
//	resync_cause      a resolved resync whose object no longer differs from the repository records a check of the cause
//	                  (verified cause; cure cause_removed with verify.cure) (needs kube_state and workload_spec)
type Fixes20261214Config struct {
	Origin         bool `yaml:"origin,omitempty"`
	StrayOverDrift bool `yaml:"stray_over_drift,omitempty"`
	DriftMemory    bool `yaml:"drift_memory,omitempty"`
	StrayCluster   bool `yaml:"stray_cluster,omitempty"`
	UpstreamFacts  bool `yaml:"upstream_facts,omitempty"`
	ResyncCause    bool `yaml:"resync_cause,omitempty"`
	// RevertOnlyCause: decide reads it (axisrules.Fixes.RevertOnlyCause).
	RevertOnlyCause bool `yaml:"revert_only_cause,omitempty"`
}

// FixesOf: the switches as decide reads them (zero = off).
func (c *Config) FixesOf() axisrules.Fixes {
	x := c.Fixes20261214
	if x == nil {
		return axisrules.Fixes{}
	}
	return axisrules.Fixes{Origin: x.Origin, StrayOverDrift: x.StrayOverDrift, DriftMemory: x.DriftMemory, RevertOnlyCause: x.RevertOnlyCause}
}

// checkFixes20261214: the switches that need the drift check have it; baseline markers need the workload spec.
func (c *Config) checkFixes20261214() error {
	if x := c.Fixes20261214; x != nil && (x.StrayOverDrift || x.DriftMemory) {
		if c.KubeState == nil || !c.WorkloadSpec {
			return fmt.Errorf("fixes_2026_12_14.stray_over_drift / drift_memory need kube_state and workload_spec: true (the drift check)")
		}
	}
	if x := c.Fixes20261214; x != nil {
		switch {
		case x.StrayCluster && c.KubeState == nil:
			return fmt.Errorf("fixes_2026_12_14.stray_cluster needs kube_state")
		case x.UpstreamFacts && (c.RecentChange == nil || !c.WorkloadSpec):
			return fmt.Errorf("fixes_2026_12_14.upstream_facts needs recent_change and workload_spec: true (the dependencies come from the rendered environment)")
		case x.RevertOnlyCause && !c.WorkloadSpec:
			return fmt.Errorf("fixes_2026_12_14.revert_only_cause needs workload_spec: true (whether the commit only set up the condition is checked against the ConfigMaps / Secrets the rendered workload references)")
		case x.ResyncCause && (c.KubeState == nil || !c.WorkloadSpec):
			return fmt.Errorf("fixes_2026_12_14.resync_cause needs kube_state and workload_spec: true (the drift check compares with the rendered repository)")
		}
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

// fixes: the section, a zero one when absent (the switches decide does not read: stray_cluster, upstream_facts,
// resync_cause).
func (c *Config) fixes() Fixes20261214Config {
	if c.Fixes20261214 == nil {
		return Fixes20261214Config{}
	}
	return *c.Fixes20261214
}
