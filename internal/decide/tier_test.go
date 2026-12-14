package decide_test

import (
	"testing"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
)

func TestParseTier(t *testing.T) {
	for in, want := range map[string]decide.Tier{"": decide.TierDefault, "default": decide.TierDefault, "lab": decide.TierLab} {
		if got, err := decide.ParseTier(in); err != nil || got != want {
			t.Errorf("%q: %q %v", in, got, err)
		}
	}
	for _, in := range []string{"Lab", "wide", "production"} {
		if _, err := decide.ParseTier(in); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
	if decide.Tier("").Name() != "default" || decide.TierLab.Name() != "lab" {
		t.Error("names")
	}
}

// The difference table: the default tier (and the zero value) changes nothing; the lab tier only what it lists.
func TestTierDiffTable(t *testing.T) {
	if (decide.TierDiff{}) != decide.TierDefault.Diff() || (decide.TierDiff{}) != decide.Tier("").Diff() {
		t.Errorf("default tier has differences: %+v", decide.TierDefault.Diff())
	}
	if want := (decide.TierDiff{EnvValueDrift: true}); decide.TierLab.Diff() != want {
		t.Errorf("lab tier %+v, want %+v", decide.TierLab.Diff(), want)
	}
}

// Env values changed live (kube_state remedy_k8s_drift_env, written only by a lab-tier provider): resync only in the
// lab tier; a drift without them is resynced in both tiers, as before.
func TestPlatformFixEnvDriftByTier(t *testing.T) {
	base := map[string]string{"remedy_k8s_drift": "1", "remedy_k8s_drift_kind": "Deployment", "remedy_k8s_drift_name": "worker"}
	with := func(extra map[string]string) contract.Symptom {
		l := map[string]string{}
		for k, v := range base {
			l[k] = v
		}
		for k, v := range extra {
			l[k] = v
		}
		return contract.Symptom{Target: contract.Target{Labels: l}}
	}
	c := &contract.Conclusion{Category: "config_drift", Layer: contract.L1Config}
	for _, tc := range []struct {
		name   string
		tier   decide.Tier
		labels map[string]string
		resync bool
	}{
		{"default, drift without env", decide.TierDefault, nil, true},
		{"lab, drift without env", decide.TierLab, nil, true},
		{"default, env drift", decide.TierDefault, map[string]string{"remedy_k8s_drift_env": "1"}, false},
		{"zero tier, env drift", "", map[string]string{"remedy_k8s_drift_env": "2"}, false},
		{"lab, env drift", decide.TierLab, map[string]string{"remedy_k8s_drift_env": "1"}, true},
		{"lab, env drift label 0", decide.TierLab, map[string]string{"remedy_k8s_drift_env": "0"}, true},
	} {
		f := axisrules.PlatformFix(tc.tier, c, with(tc.labels))
		if (f != nil) != tc.resync {
			t.Errorf("%s: %+v", tc.name, f)
		}
		if f != nil && (f.Op != "resync" || len(f.Fields) != 2 || f.Fields["name"] != "worker" || f.Value != nil) {
			t.Errorf("%s: %+v", tc.name, f)
		}
	}
	// the lab tier leaves Decide and Expected as they are (no entry of its difference table applies to them yet)
	for _, w := range decide.Wheres {
		for _, o := range decide.Origins {
			a := decide.Axes{Where: w, Origin: o}
			for _, pr := range []bool{true, false} {
				if axisrules.Expected(decide.TierLab, a, pr) != axisrules.Expected(decide.TierDefault, a, pr) {
					t.Errorf("Expected %+v differs by tier", a)
				}
			}
			in := axisrules.Input{Category: "config_drift", Axes: a, Facts: axisrules.Facts{Repo: axisrules.RepoYes, Rollout: true}}
			def := axisrules.Decide(in)
			in.Tier = decide.TierLab
			if lab := axisrules.Decide(in); lab.Kind != def.Kind || (lab.Fix == nil) != (def.Fix == nil) {
				t.Errorf("Decide %+v differs by tier", a)
			}
		}
	}
}
