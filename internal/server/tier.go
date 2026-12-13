package server

// Action policy tier and data class (design §6.22). Two top-level keys of remedy.yaml:
//
//	data_class: synthetic | personal | production    what data this instance sees (default production). A component's
//	                                                  own data class (regression.data_class) may not be wider than it.
//	action_policy: {tier: default | lab}              default (the default): the action policy as it is. lab: LAB ONLY,
//	                                                  the difference table decide.TierDiff — refused unless lab: true,
//	                                                  data_class: synthetic and mode: pr are all set; logged at WARN on
//	                                                  every build and every decision the lab tier makes.

import (
	"fmt"
	"log/slog"

	"github.com/MIERAI/remedy-platform/internal/decide"
)

// ActionPolicyConfig: action_policy.
type ActionPolicyConfig struct {
	Tier string `yaml:"tier,omitempty"` // default (the default) | lab
	// Allow: the allow-list of actions (decide.AllowPolicy); nil = off (the action policy as before). Every tier.
	Allow *AllowConfig `yaml:"allow,omitempty"`
}

// AllowConfig: action_policy.allow.
//
//	action_policy:
//	  allow:
//	    min_confidence: 0.8          # an AI conclusion below this is report-only (0 = no threshold)
//	    needs_human: true            # a fix with fields a human must fill is report-only
//	    rules:                       # the first match decides; actions: revert | fix ([] = report-only)
//	      - {where: runtime_config, actions: []}
//	      - {category: probe_misconfiguration, actions: [fix]}
//	    default: [revert, fix]       # no rule matched (omitted = every action)
type AllowConfig struct {
	MinConfidence float64            `yaml:"min_confidence,omitempty"`
	NeedsHuman    bool               `yaml:"needs_human,omitempty"`
	Rules         []decide.AllowRule `yaml:"rules,omitempty"`
	Default       []string           `yaml:"default,omitempty"`
}

// AllowPolicy: the configured allow-list (nil = off).
func (c *Config) AllowPolicy() *decide.AllowPolicy {
	a := c.ActionPolicy.Allow
	if a == nil {
		return nil
	}
	return &decide.AllowPolicy{MinConfidence: a.MinConfidence, NeedsHuman: a.NeedsHuman, Rules: a.Rules, Default: a.Default}
}

// Data classes, widest (least sensitive) first.
const (
	DataSynthetic  = "synthetic"
	DataPersonal   = "personal"
	DataProduction = "production"
)

// dataRank: the sensitivity of a data class (a wider class is a lower rank); -1 = not a data class.
func dataRank(class string) int {
	switch class {
	case DataSynthetic:
		return 0
	case DataPersonal:
		return 1
	case DataProduction:
		return 2
	}
	return -1
}

// dataClass: the instance's data class (data_class; production when not set).
func (c *Config) dataClass() string {
	if c.DataClass == "" {
		return DataProduction
	}
	return c.DataClass
}

// PolicyTier: the action policy tier (checked at load; default when not set).
func (c *Config) PolicyTier() decide.Tier {
	t, err := decide.ParseTier(c.ActionPolicy.Tier)
	if err != nil {
		return decide.TierDefault
	}
	return t
}

// regressionDataClass: regression.data_class, or the instance's data class when the component sets none.
func (c *Config) regressionDataClass() string {
	if g := c.Regression; g != nil && g.DataClass != "" {
		return g.DataClass
	}
	if c.DataClass != "" {
		return c.DataClass
	}
	return ""
}

// checkPolicyTier validates data_class and action_policy (called from checkExtra: lab is a key of lab.go).
func (c *Config) checkPolicyTier(lab bool) error {
	if c.DataClass != "" && dataRank(c.DataClass) < 0 {
		return fmt.Errorf("data_class %q (synthetic | personal | production)", c.DataClass)
	}
	t, err := decide.ParseTier(c.ActionPolicy.Tier)
	if err != nil {
		return err
	}
	if err := c.AllowPolicy().Validate(); err != nil {
		return err
	}
	if t == decide.TierLab {
		var missing []string
		if !lab {
			missing = append(missing, "lab: true")
		}
		if c.dataClass() != DataSynthetic {
			missing = append(missing, fmt.Sprintf("data_class: synthetic (it is %s)", c.dataClass()))
		}
		if c.Mode != ModePR {
			missing = append(missing, fmt.Sprintf("mode: pr (it is %q)", c.Mode))
		}
		if len(missing) > 0 {
			return fmt.Errorf("action_policy.tier lab is for lab environments with synthetic data only: it also needs %v (never on a real system)", missing)
		}
	}
	// a component's data class is never wider than the instance's (only compared when data_class is set: configurations
	// written before it keep their component's own class)
	if g := c.Regression; g != nil && c.DataClass != "" {
		if rc := c.regressionDataClass(); dataRank(rc) >= 0 && dataRank(rc) < dataRank(c.DataClass) {
			return fmt.Errorf("regression.data_class %s is wider than the instance's data_class %s", rc, c.DataClass)
		}
	}
	return nil
}

// logPolicyTier: the lab tier, loudly, on every build.
func (c *Config) logPolicyTier(log *slog.Logger) {
	t := c.PolicyTier()
	if t != decide.TierLab {
		return
	}
	log.Warn("LAB ONLY: action_policy.tier lab — the action policy's lab difference table is on (env values changed live are drift → resync). "+
		"Synthetic data only; never use this on a real system.", "tier", t.Name(), "data_class", c.dataClass(), "mode", c.Mode, "diff", fmt.Sprintf("%+v", t.Diff()))
}
