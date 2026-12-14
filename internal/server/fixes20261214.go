package server

import (
	"fmt"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/decide"
)

// Fixes20261214Config: remedy.yaml fixes_2026_12_14 — switches against platform-side mechanisms that turned correct
// conclusions into wrong actions (design §6.24). Each is off by default; with all off (or the section absent)
// everything is byte for byte as before.
//
//	origin            a rollout is also read from the pod template when no new pod started; the scheduling place's fix
//	                  surface has every pod spec field the scheduler reads; the referenced-configuration check overrides
//	                  the origin only when a workload commit can explain the place (decide.Fixes.Origin)
//	stray_over_drift  a stray object that names a drifted object in what it runs wins over the drift: no resync of it,
//	                  the rule engine reports the stray object (needs kube_state and workload_spec)
//	drift_memory      a drift seen shortly before on an object restored after the symptom started still counts as the
//	                  drift finding an out_of_band origin needs (needs kube_state and workload_spec)
type Fixes20261214Config struct {
	Origin         bool `yaml:"origin,omitempty"`
	StrayOverDrift bool `yaml:"stray_over_drift,omitempty"`
	DriftMemory    bool `yaml:"drift_memory,omitempty"`
}

// FixesOf: the switches as decide reads them (zero = off).
func (c *Config) FixesOf() decide.Fixes {
	x := c.Fixes20261214
	if x == nil {
		return decide.Fixes{}
	}
	return decide.Fixes{Origin: x.Origin, StrayOverDrift: x.StrayOverDrift, DriftMemory: x.DriftMemory}
}

// checkFixes20261214: the switches that need the drift check have it; baseline markers need the workload spec.
func (c *Config) checkFixes20261214() error {
	if x := c.Fixes20261214; x != nil && (x.StrayOverDrift || x.DriftMemory) {
		if c.KubeState == nil || !c.WorkloadSpec {
			return fmt.Errorf("fixes_2026_12_14.stray_over_drift / drift_memory need kube_state and workload_spec: true (the drift check)")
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
