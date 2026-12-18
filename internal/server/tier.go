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
	"strings"

	"github.com/MIERAI/remedy-platform/internal/decide"
	"github.com/MIERAI/remedy-platform/internal/fixer/apifactory"
	"github.com/MIERAI/remedy-platform/internal/fixer/gitops"
	"github.com/MIERAI/remedy-platform/internal/fixer/live"
	"github.com/MIERAI/remedy-platform/internal/fixer/sloplatform"
	"github.com/MIERAI/remedy-platform/internal/policy"
)

// ActionPolicyConfig: action_policy.
type ActionPolicyConfig struct {
	Tier string `yaml:"tier,omitempty"` // default (the default) | lab
	// Allow: the allow-list of actions (decide.AllowPolicy); nil = off (the action policy as before). Every tier.
	Allow *AllowConfig `yaml:"allow,omitempty"`
	// RevertOnlyCause: a revert of the repository commit is the action only when it removes just the cause: a commit
	// with fault-related changes outside the place's fix surface (a whole container for a per-container place), or one
	// that only set up the condition (at a configuration place, referenced configuration written outside the
	// repository after it), is report-only (axisrules.Fixes.RevertOnlyCause; the origin is unchanged). It also runs
	// the referenced-configuration check (labels only). Needs workload_spec. Default: on when workload_spec is on
	// (2026-12-17, defaults.go); false turns it off. Formerly fixes_2026_12_14.revert_only_cause.
	RevertOnlyCause bool `yaml:"-"`
	// RevertOnlyCauseSet: revert_only_cause as written (nil = not written: the default above).
	RevertOnlyCauseSet *bool `yaml:"revert_only_cause,omitempty"`
	// RevertNetworkFields: ACTION-POLICY 3 narrowed for one case: a network fault whose repository commit (the
	// platform's finding, a single-workload change) changed only the workload's own pod template network fields
	// (hostAliases, dnsPolicy, dnsConfig, a container's ports; not hostNetwork) is reverted (revert-change PR); hostAliases
	// joins the network place's fix surface (axisrules.Fixes.RevertNetworkFields). NetworkPolicy, Service, Ingress
	// and cluster-level objects stay a human's. Default off.
	RevertNetworkFields bool `yaml:"revert_network_fields,omitempty"`
	// RevertUpstream: a revert-change may undo the repository commit of a workload the alerting one depends on (same
	// namespace and repository), when the platform's facts show that workload's commit followed by its rollout before
	// the symptom (the dependency localization's suspect, or the upstream facts); the model's culprit only picks which
	// workload's facts are read (axisrules.Fixes.RevertUpstream). PR only; verified on the alerting symptom. Default off.
	RevertUpstream bool `yaml:"revert_upstream,omitempty"`
	// RevertRecentCommit: the model-free stage recent_commit (internal/recentcommit), last of the model-free stages:
	// when nothing else concluded, the alerting workload's most recent repository commit (rolled out, at most 30m
	// before the symptom, a single-workload change) whose fault-related fields lie in the fix surfaces of the places
	// the symptom's family can come from is concluded as the cause; the axis rules decide its action (revert-change, or
	// report-only under revert_only_cause, the allow-list or a place left to a human). Needs recent_change and
	// workload_spec. Default: on when both are configured (2026-12-17, defaults.go); false turns it off.
	RevertRecentCommit bool `yaml:"-"`
	// RevertRecentCommitSet: revert_recent_commit as written (nil = not written: the default above).
	RevertRecentCommitSet *bool `yaml:"revert_recent_commit,omitempty"`
}

// AllowConfig: action_policy.allow.
//
//	action_policy:
//	  allow:
//	    min_confidence: 0.8          # an AI conclusion below this is report-only (0 = no threshold)
//	    needs_human: true            # a fix with fields a human must fill is report-only
//	    rules:                       # the first match decides; actions: revert | fix | <plugin>/<op> ([] = report-only)
//	      - {where: runtime_config, actions: []}
//	      - {category: probe_misconfiguration, actions: [fix]}
//	      - {where: capacity, actions: [revert, gitops/resync]}   # an op allows that op only (gitops/set-replicas is not)
//	    default: [revert, fix]       # no rule matched (omitted = every action)
//	    mitigations: [gitops/rollback]  # mitigation ops that may become a PR (omitted = not checked; [] = none)
//
// The allow-list is applied to the conclusion's action (axisrules.Decide) and once more to the finished diagnosis
// (decide.AllowPolicy.Final): a rule's own fix and the drift reconciliation's resync go through it too.
type AllowConfig struct {
	MinConfidence float64            `yaml:"min_confidence,omitempty"`
	NeedsHuman    bool               `yaml:"needs_human,omitempty"`
	Rules         []decide.AllowRule `yaml:"rules,omitempty"`
	Default       []string           `yaml:"default,omitempty"`
	Mitigations   []string           `yaml:"mitigations,omitempty"`
}

// AllowPolicy: the configured allow-list (nil = off).
func (c *Config) AllowPolicy() *decide.AllowPolicy {
	a := c.ActionPolicy.Allow
	if a == nil {
		return nil
	}
	return &decide.AllowPolicy{MinConfidence: a.MinConfidence, NeedsHuman: a.NeedsHuman, Rules: a.Rules, Default: a.Default, Mitigations: a.Mitigations}
}

// CheckAllow: an allow section as the configuration check takes it (actions, wheres, threshold, ops); nil = off.
func CheckAllow(a *AllowConfig) error {
	if a == nil {
		return nil
	}
	p := &decide.AllowPolicy{MinConfidence: a.MinConfidence, NeedsHuman: a.NeedsHuman, Rules: a.Rules, Default: a.Default, Mitigations: a.Mitigations}
	if err := p.Validate(); err != nil {
		return err
	}
	return checkAllowOps(a)
}

// knownOps: every <plugin>/<op> of a fixer plugin the platform knows.
func knownOps() map[string]bool {
	known := map[string]bool{"issue/open-issue": true}
	for _, op := range gitops.Ops() {
		known["gitops/"+op] = true
	}
	for _, op := range apifactory.Ops() {
		known["api-factory/"+op] = true
	}
	for _, op := range sloplatform.Ops() {
		known["slo-platform/"+op] = true
	}
	for _, op := range live.Ops() {
		known[live.Plugin+"/"+op] = true
	}
	return known
}

// checkAllowOps: every <plugin>/<op> the allow-list names is an op of a fixer plugin the platform knows.
func checkAllowOps(a *AllowConfig) error {
	if a == nil {
		return nil
	}
	known := knownOps()
	check := func(where string, acts []string) error {
		for _, x := range acts {
			if strings.Contains(x, "/") && !known[x] {
				return fmt.Errorf("action_policy.allow%s: %q is not an op of a fixer plugin", where, x)
			}
		}
		return nil
	}
	for i, r := range a.Rules {
		if err := check(fmt.Sprintf(".rules[%d]", i), r.Actions); err != nil {
			return err
		}
	}
	if err := check(".default", a.Default); err != nil {
		return err
	}
	return check(".mitigations", a.Mitigations)
}

// VocabOf: the where vocabulary (remedy.yaml vocab; checked at load, the vocabulary as it has been when not set).
func (c *Config) VocabOf() decide.Vocab {
	v, err := decide.ParseVocab(c.Vocab)
	if err != nil {
		return decide.VocabV1
	}
	return v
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
	if err := checkAllowOps(c.ActionPolicy.Allow); err != nil {
		return err
	}
	if _, err := decide.ParseVocab(c.Vocab); err != nil {
		return err
	}
	if t == decide.TierLab {
		if err := policy.Lab("action_policy.tier lab", lab, c.dataClass(), c.Mode, true); err != nil {
			return err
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
