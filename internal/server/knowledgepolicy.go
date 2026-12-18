package server

// The knowledge policy as one versioned section of remedy.yaml (architecture v2 A4, design §7.6): the thresholds of the
// knowledge loop, as data, like safety_policy.
//
//	knowledge_policy:
//	  version: remedy.knowledge-policy/v1                 # required
//	  candidate: {min_verified_cases: 2, distinct_signatures: 2}
//	  screen: {max_false_fires: 0}
//	  promote: {consecutive_correct: 3}
//	  demote: {shadow_failures: 1, demoted_failures: 2, window: 5}
//
// Every item left out keeps the default (knowledge.DefaultPolicy). The platform computes what the thresholds give
// (remedy knowledge screen / stats, remedy learn --verified-only); nothing here changes an entry's status at run time.

import (
	"fmt"

	"github.com/MIERAI/remedy-platform/internal/knowledge"
)

// KnowledgePolicyConfig: knowledge_policy.
type KnowledgePolicyConfig struct {
	Version   string                    `yaml:"version"`
	Candidate *KnowledgeCandidatePolicy `yaml:"candidate,omitempty"`
	Screen    *KnowledgeScreenPolicy    `yaml:"screen,omitempty"`
	Promote   *KnowledgePromotePolicy   `yaml:"promote,omitempty"`
	Demote    *KnowledgeDemotePolicy    `yaml:"demote,omitempty"`
	// Dormant (switch knowledge_policy.dormant, default off; design §7.6「休眠与唤醒」): a demotion names its replacement
	// (remedy knowledge apply, override lines), and remedy knowledge retest may wake a dormant (demoted) rule to shadow.
	Dormant *KnowledgeDormantPolicy `yaml:"dormant,omitempty"`
}

// KnowledgeDormantPolicy: knowledge_policy.dormant (defaults knowledge.DefaultDormant).
type KnowledgeDormantPolicy struct {
	Recent   *int `yaml:"recent,omitempty"`
	MinRight *int `yaml:"min_right,omitempty"`
}

// DormantPolicy: the dormancy parameters and whether the switch is on.
func (c *Config) DormantPolicy() (knowledge.DormantPolicy, bool) {
	d := knowledge.DefaultDormant
	k := c.KnowledgePolicyCfg
	if k == nil || k.Dormant == nil {
		return d, false
	}
	if v := k.Dormant.Recent; v != nil {
		d.Recent = *v
	}
	if v := k.Dormant.MinRight; v != nil {
		d.MinRight = *v
	}
	return d, true
}

// KnowledgeCandidatePolicy: what a learned candidate needs.
type KnowledgeCandidatePolicy struct {
	MinVerifiedCases   *int `yaml:"min_verified_cases,omitempty"`
	DistinctSignatures *int `yaml:"distinct_signatures,omitempty"`
}

// KnowledgeScreenPolicy: the thymus screen.
type KnowledgeScreenPolicy struct {
	MaxFalseFires *int `yaml:"max_false_fires,omitempty"`
}

// KnowledgePromotePolicy: shadow → active.
type KnowledgePromotePolicy struct {
	ConsecutiveCorrect *int `yaml:"consecutive_correct,omitempty"`
}

// KnowledgeDemotePolicy: active → shadow → demoted.
type KnowledgeDemotePolicy struct {
	ShadowFailures  *int `yaml:"shadow_failures,omitempty"`
	DemotedFailures *int `yaml:"demoted_failures,omitempty"`
	Window          *int `yaml:"window,omitempty"`
}

// KnowledgePolicy: the effective thresholds (the section over the defaults).
func (c *Config) KnowledgePolicy() knowledge.Policy {
	p := knowledge.DefaultPolicy
	k := c.KnowledgePolicyCfg
	if k == nil {
		return p
	}
	set := func(dst *int, v *int) {
		if v != nil {
			*dst = *v
		}
	}
	if x := k.Candidate; x != nil {
		set(&p.MinVerifiedCases, x.MinVerifiedCases)
		set(&p.DistinctSignatures, x.DistinctSignatures)
	}
	if x := k.Screen; x != nil {
		set(&p.MaxFalseFires, x.MaxFalseFires)
	}
	if x := k.Promote; x != nil {
		set(&p.PromoteConsecutive, x.ConsecutiveCorrect)
	}
	if x := k.Demote; x != nil {
		set(&p.ShadowFailures, x.ShadowFailures)
		set(&p.DemoteFailures, x.DemotedFailures)
		set(&p.Window, x.Window)
	}
	return p
}

func (c *Config) checkKnowledgePolicy() error {
	k := c.KnowledgePolicyCfg
	if k == nil {
		return nil
	}
	if k.Version != knowledge.PolicyVersion {
		return fmt.Errorf("knowledge_policy.version %q: want %s", k.Version, knowledge.PolicyVersion)
	}
	if err := c.KnowledgePolicy().Check(); err != nil {
		return err
	}
	if d, on := c.DormantPolicy(); on {
		return d.Check()
	}
	return nil
}
