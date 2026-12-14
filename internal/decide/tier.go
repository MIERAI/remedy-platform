package decide

import (
	"fmt"
)

// Tier: the action policy tier (design §6.22). The default tier is the policy as it is: Policies, humanWheres,
// configWheres, revertable and Expected unchanged, byte for byte. The lab tier is for throwaway environments with
// synthetic data only (the server refuses it unless lab: true, data_class: synthetic and mode: pr are all set); it
// changes only what its difference table (TierDiff) lists, nothing else.
type Tier string

// Tiers.
const (
	TierDefault Tier = "default"
	TierLab     Tier = "lab"
)

// ParseTier: "" (= default), default or lab.
func ParseTier(s string) (Tier, error) {
	switch Tier(s) {
	case "", TierDefault:
		return TierDefault, nil
	case TierLab:
		return TierLab, nil
	}
	return "", fmt.Errorf("action_policy.tier %q (default | lab)", s)
}

// Name: the tier as recorded (the zero value is the default tier).
func (t Tier) Name() string {
	if t == "" {
		return string(TierDefault)
	}
	return string(t)
}

// TierDiff: what a tier changes against the default tables. The zero value changes nothing (the default tier).
type TierDiff struct {
	// EnvValueDrift: a declared literal env value changed live (kube_state EnvChanges) is drift, not only evidence:
	// the one drifted object reaches the drift resync (rule drift-resync, PlatformFix). The resync writes an
	// annotation, never a value; references (valueFrom) are never compared as values. Default tier: evidence only.
	EnvValueDrift bool
}

// tierDiffs: the difference table. A tier that is not listed changes nothing.
var tierDiffs = map[Tier]TierDiff{
	TierLab: {EnvValueDrift: true},
}

// Diff: the tier's differences from the default tables.
func (t Tier) Diff() TierDiff { return tierDiffs[t] }
