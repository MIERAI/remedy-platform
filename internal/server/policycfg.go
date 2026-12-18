package server

// The safety policy as one versioned section of remedy.yaml (architecture v2 A3, design §7.4): every parameter of a
// safety rule the platform enforces, in one place.
//
//	safety_policy:
//	  version: remedy.policy/v1          # required
//	  tier: default                      # was action_policy.tier
//	  allow: {...}                       # was action_policy.allow (the same shape)
//	  revert_only_cause: false           # was action_policy.revert_only_cause
//	  revert_network_fields: false       # also action_policy.revert_network_fields
//	  repeat: {limit: 2, window: 30m}    # was restart_limit.repeat (ladder: [mitigation, human] | [human])
//	  storm: {limit: 3, window: 30m}     # also restart_limit.storm: PRs of one namespace, any action
//	  intensity: {limit: 3, window: 30m, backoff: 10m}   # was restart_limit.intensity
//	  max_attempts: 2                    # fixes tried for one incident before it goes to a human (≥ 1)
//	  prs_per_repo_per_day: 3            # was limits.prs_per_repo_per_day
//	  accuracy_gate: {window: 30, min_samples: 20, threshold: 0.9}
//	  op_precision: {...}                # was gate.op_precision
//	  cluster_wide_reads: true           # kube_state reads outside the namespace (default: only data_class synthetic)
//
// Every item left out keeps today's default. The old keys are still read; an item set both here and under its old key
// is refused (one place). `remedy policy show` prints the effective policy: every item with its value, the old keys
// mapped in, and the rules that have no parameter.

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/MIERAI/remedy-platform/internal/decide"
	"github.com/MIERAI/remedy-platform/internal/policy"
	"github.com/MIERAI/remedy-platform/internal/propose"
)

// PolicyVersion: the version of the safety_policy section this platform reads.
const PolicyVersion = "remedy.policy/v1"

// Defaults of the items that have no old key.
const (
	DefaultGateWindow     = 30
	DefaultGateMinSamples = 20
	DefaultGateThreshold  = 0.90
)

// SafetyPolicyConfig: safety_policy. nil items = the old key, else the default.
type SafetyPolicyConfig struct {
	Version         string       `yaml:"version"`
	Tier            string       `yaml:"tier,omitempty"`
	Allow           *AllowConfig `yaml:"allow,omitempty"`
	RevertOnlyCause *bool        `yaml:"revert_only_cause,omitempty"`
	// RevertNetworkFields: action_policy.revert_network_fields (ActionPolicyConfig.RevertNetworkFields).
	RevertNetworkFields *bool               `yaml:"revert_network_fields,omitempty"`
	Repeat              *RepeatConfig       `yaml:"repeat,omitempty"`
	Storm               *RepeatBound        `yaml:"storm,omitempty"`
	Intensity           *IntensityConfig    `yaml:"intensity,omitempty"`
	MaxAttempts         *int                `yaml:"max_attempts,omitempty"`
	PRsPerRepoPerDay    *int                `yaml:"prs_per_repo_per_day,omitempty"`
	AccuracyGate        *AccuracyGateConfig `yaml:"accuracy_gate,omitempty"`
	OpPrecision         *OpPrecisionConfig  `yaml:"op_precision,omitempty"`
	// NeedsHumanFields / MitigationOnlyOps: added to the safety gate's op table (policy.DefaultOps); a configuration
	// can add, never take away.
	NeedsHumanFields  map[string][]string `yaml:"needs_human_fields,omitempty"`
	MitigationOnlyOps []string            `yaml:"mitigation_only_ops,omitempty"`
	// ClusterWideReads: kube_state also reads outside the incident's namespace (`kubectl get -A`: foreign workloads,
	// admission objects; the stray check's cluster-wide list). Not set = by data class: on for synthetic, off for
	// personal / production (opt in with true).
	ClusterWideReads *bool `yaml:"cluster_wide_reads,omitempty"`
}

// AccuracyGateConfig: safety_policy.accuracy_gate (gate.Accuracy; 0 = the default).
type AccuracyGateConfig struct {
	Window     int     `yaml:"window,omitempty"`
	MinSamples int     `yaml:"min_samples,omitempty"`
	Threshold  float64 `yaml:"threshold,omitempty"`
	// ColdStart: gate.cold_start (coldstart.go); shown by policy show only when on.
	ColdStart *bool `yaml:"cold_start,omitempty"`
}

// applySafetyPolicy: the safety_policy section into the fields the platform reads (the old keys' fields), after
// checking its version, its values and that no item is set in two places. Called first by check.
func (c *Config) applySafetyPolicy() error {
	p := c.SafetyPolicy
	if p == nil {
		return nil
	}
	if p.Version != PolicyVersion {
		return fmt.Errorf("safety_policy.version %q: want %s", p.Version, PolicyVersion)
	}
	both := func(item, old string) error {
		return fmt.Errorf("safety_policy.%s and %s are the same setting: set it in one place (safety_policy.%s)", item, old, item)
	}
	if p.Tier != "" {
		if c.ActionPolicy.Tier != "" {
			return both("tier", "action_policy.tier")
		}
		c.ActionPolicy.Tier = p.Tier
	}
	if p.Allow != nil {
		if c.ActionPolicy.Allow != nil {
			return both("allow", "action_policy.allow")
		}
		c.ActionPolicy.Allow = p.Allow
	}
	if p.RevertOnlyCause != nil {
		if c.ActionPolicy.RevertOnlyCauseSet != nil {
			return both("revert_only_cause", "action_policy.revert_only_cause")
		}
		c.ActionPolicy.RevertOnlyCauseSet = p.RevertOnlyCause
	}
	if p.RevertNetworkFields != nil {
		if c.ActionPolicy.RevertNetworkFields {
			return both("revert_network_fields", "action_policy.revert_network_fields")
		}
		c.ActionPolicy.RevertNetworkFields = *p.RevertNetworkFields
	}
	if p.Repeat != nil || p.Intensity != nil || p.Storm != nil {
		if c.RestartLimit == nil {
			c.RestartLimit = &RestartLimitConfig{}
		}
		if p.Repeat != nil {
			if c.RestartLimit.Repeat != nil {
				return both("repeat", "restart_limit.repeat")
			}
			c.RestartLimit.Repeat = p.Repeat
		}
		if p.Storm != nil {
			if c.RestartLimit.Storm != nil {
				return both("storm", "restart_limit.storm")
			}
			c.RestartLimit.Storm = p.Storm
		}
		if p.Intensity != nil {
			if c.RestartLimit.Intensity != nil {
				return both("intensity", "restart_limit.intensity")
			}
			c.RestartLimit.Intensity = p.Intensity
		}
	}
	if p.MaxAttempts != nil && *p.MaxAttempts < 1 {
		return fmt.Errorf("safety_policy.max_attempts %d: want ≥ 1", *p.MaxAttempts)
	}
	if p.PRsPerRepoPerDay != nil {
		if c.Limits.PRsPerRepoPerDay != 0 {
			return both("prs_per_repo_per_day", "limits.prs_per_repo_per_day")
		}
		if *p.PRsPerRepoPerDay < 1 {
			return fmt.Errorf("safety_policy.prs_per_repo_per_day %d: want ≥ 1", *p.PRsPerRepoPerDay)
		}
		c.Limits.PRsPerRepoPerDay = *p.PRsPerRepoPerDay
	}
	if g := p.AccuracyGate; g != nil {
		if g.Window < 0 || g.MinSamples < 0 || g.Threshold < 0 || g.Threshold > 1 {
			return fmt.Errorf("safety_policy.accuracy_gate: window / min_samples ≥ 0, threshold in [0, 1]")
		}
		if g.ColdStart != nil {
			if c.Gate.ColdStart {
				return both("accuracy_gate.cold_start", "gate.cold_start")
			}
			c.Gate.ColdStart = *g.ColdStart
		}
	}
	known := knownOps()
	for op := range p.NeedsHumanFields {
		if !known[op] {
			return fmt.Errorf("safety_policy.needs_human_fields: %q is not an op of a fixer plugin", op)
		}
	}
	for _, op := range p.MitigationOnlyOps {
		if !known[op] {
			return fmt.Errorf("safety_policy.mitigation_only_ops: %q is not an op of a fixer plugin", op)
		}
	}
	if p.OpPrecision != nil {
		if c.Gate.OpPrecision != nil {
			return both("op_precision", "gate.op_precision")
		}
		c.Gate.OpPrecision = p.OpPrecision
	}
	return nil
}

// maxAttempts: Deps.MaxAttempts (0 = DefaultMaxAttempts).
func (c *Config) maxAttempts() int {
	if p := c.SafetyPolicy; p != nil && p.MaxAttempts != nil {
		return *p.MaxAttempts
	}
	return 0
}

// policyOps: the safety gate's op table: policy.DefaultOps plus the section's additions (nil = the defaults).
func (c *Config) policyOps() *policy.Ops {
	p := c.SafetyPolicy
	if p == nil || (len(p.NeedsHumanFields) == 0 && len(p.MitigationOnlyOps) == 0) {
		return nil
	}
	out := &policy.Ops{NeedsHuman: map[string][]string{}}
	for op, fs := range policy.DefaultOps.NeedsHuman {
		out.NeedsHuman[op] = append(out.NeedsHuman[op], fs...)
	}
	for op, fs := range p.NeedsHumanFields {
		for _, f := range fs {
			if !slices.Contains(out.NeedsHuman[op], f) {
				out.NeedsHuman[op] = append(out.NeedsHuman[op], f)
			}
		}
	}
	out.MitigationOnly = append(out.MitigationOnly, policy.DefaultOps.MitigationOnly...)
	for _, op := range p.MitigationOnlyOps {
		if !slices.Contains(out.MitigationOnly, op) {
			out.MitigationOnly = append(out.MitigationOnly, op)
		}
	}
	return out
}

// clusterWideReads: whether kube_state reads outside the namespace (safety_policy.cluster_wide_reads; not set = only
// with data_class synthetic).
func (c *Config) clusterWideReads() bool {
	if p := c.SafetyPolicy; p != nil && p.ClusterWideReads != nil {
		return *p.ClusterWideReads
	}
	return c.dataClass() == DataSynthetic
}

// accuracyGate: the accuracy gate's window, sample minimum and threshold (0 = the gate's default).
func (c *Config) accuracyGate() AccuracyGateConfig {
	if p := c.SafetyPolicy; p != nil && p.AccuracyGate != nil {
		return *p.AccuracyGate
	}
	return AccuracyGateConfig{}
}

// EffectivePolicy: the safety policy in force — every item with its value (set here, mapped from its old key, or the
// default) — as `remedy policy show` prints it, and its digest (sha256 of that text, first 16 hex digits).
func (c *Config) EffectivePolicy() (string, string, error) {
	type bound struct {
		Limit  int    `yaml:"limit"`
		Window string `yaml:"window"`
	}
	type repeat struct {
		Limit   int              `yaml:"limit"`
		Window  string           `yaml:"window"`
		Actions map[string]bound `yaml:"actions,omitempty"`
		Ladder  []string         `yaml:"ladder,omitempty"`
	}
	type intensity struct {
		Limit   int    `yaml:"limit"`
		Window  string `yaml:"window"`
		Backoff string `yaml:"backoff"`
	}
	type allow struct {
		MinConfidence float64            `yaml:"min_confidence"`
		NeedsHuman    bool               `yaml:"needs_human"`
		Rules         []decide.AllowRule `yaml:"rules"`
		Default       []string           `yaml:"default"`
		Mitigations   []string           `yaml:"mitigations"`
	}
	type opPrecision struct {
		Window     int     `yaml:"window"`
		MinSamples int     `yaml:"min_samples"`
		Threshold  float64 `yaml:"threshold"`
	}
	type doc struct {
		Version         string `yaml:"version"`
		Tier            string `yaml:"tier"`
		Allow           *allow `yaml:"allow"`
		RevertOnlyCause bool   `yaml:"revert_only_cause"`
		// only when on: the effective policy and its digest are unchanged with it off
		RevertNetworkFields bool                `yaml:"revert_network_fields,omitempty"`
		Repeat              *repeat             `yaml:"repeat"`
		Storm               *bound              `yaml:"storm,omitempty"` // only when on (the digest is unchanged off)
		Intensity           *intensity          `yaml:"intensity"`
		MaxAttempts         int                 `yaml:"max_attempts"`
		MaxMitigations      int                 `yaml:"max_mitigations"`
		PRsPerRepoPerDay    int                 `yaml:"prs_per_repo_per_day"`
		AccuracyGate        AccuracyGateConfig  `yaml:"accuracy_gate"`
		OpPrecision         *opPrecision        `yaml:"op_precision"`
		NeedsHuman          map[string][]string `yaml:"needs_human_fields"`
		MitigationOnly      []string            `yaml:"mitigation_only_ops"`
		ClusterWideReads    bool                `yaml:"cluster_wide_reads"`
		Fixed               []string            `yaml:"fixed"`
	}
	dur := func(d Duration) string { return time.Duration(d).String() }
	or := func(v, def int) int {
		if v == 0 {
			return def
		}
		return v
	}
	d := doc{Version: PolicyVersion, Tier: string(c.PolicyTier()), RevertOnlyCause: c.ActionPolicy.RevertOnlyCause,
		RevertNetworkFields: c.ActionPolicy.RevertNetworkFields,
		MaxAttempts:         or(c.maxAttempts(), DefaultMaxAttempts), MaxMitigations: propose.MaxMitigations,
		PRsPerRepoPerDay: or(c.Limits.PRsPerRepoPerDay, propose.DefaultMaxPRsPerDay), Fixed: FixedSafetyRules}
	if a := c.ActionPolicy.Allow; a != nil {
		d.Allow = &allow{MinConfidence: a.MinConfidence, NeedsHuman: a.NeedsHuman, Rules: a.Rules, Default: a.Default, Mitigations: a.Mitigations}
	}
	if rl := c.RestartLimit; rl != nil && rl.Repeat != nil {
		r := &repeat{Limit: rl.Repeat.Limit, Window: dur(rl.Repeat.Window), Ladder: rl.Repeat.Ladder}
		for k, b := range rl.Repeat.Actions {
			if r.Actions == nil {
				r.Actions = map[string]bound{}
			}
			r.Actions[k] = bound{Limit: b.Limit, Window: dur(b.Window)}
		}
		d.Repeat = r
	}
	if rl := c.RestartLimit; rl != nil && rl.Storm != nil {
		d.Storm = &bound{Limit: rl.Storm.Limit, Window: dur(rl.Storm.Window)}
	}
	if rl := c.RestartLimit; rl != nil && rl.Intensity != nil {
		d.Intensity = &intensity{Limit: rl.Intensity.Limit, Window: dur(rl.Intensity.Window), Backoff: dur(rl.Intensity.Backoff)}
	}
	g := c.accuracyGate()
	d.AccuracyGate = AccuracyGateConfig{Window: or(g.Window, DefaultGateWindow), MinSamples: or(g.MinSamples, DefaultGateMinSamples), Threshold: g.Threshold}
	if d.AccuracyGate.Threshold == 0 {
		d.AccuracyGate.Threshold = DefaultGateThreshold
	}
	if c.Gate.ColdStart { // only when on: the effective policy and its digest are unchanged with it off
		on := true
		d.AccuracyGate.ColdStart = &on
	}
	if op := c.Gate.OpPrecision; op != nil {
		d.OpPrecision = &opPrecision{Window: or(op.Window, 20), MinSamples: or(op.MinSamples, 5), Threshold: op.Threshold}
		if d.OpPrecision.Threshold == 0 {
			d.OpPrecision.Threshold = 0.5
		}
	}
	ops := c.policyOps()
	if ops == nil {
		ops = &policy.DefaultOps
	}
	d.NeedsHuman, d.MitigationOnly = ops.NeedsHuman, ops.MitigationOnly
	d.ClusterWideReads = c.clusterWideReads()
	b, err := yaml.Marshal(map[string]doc{"safety_policy": d})
	if err != nil {
		return "", "", err
	}
	h := sha256.Sum256(b)
	return string(b), hex.EncodeToString(h[:8]), nil
}

// FixedSafetyRules: the safety rules that have no parameter (listed by `remedy policy show`; not configurable).
var FixedSafetyRules = []string{
	"never merges: the forge port has no merge (a human merges; internal/arch checks it)",
	"read-only observation: sources only read; queries use read-only credentials",
	"a model's fix is one declared op with scalar values, never a diff",
	"an accuracy-gate error or crash is report-only",
	"L3 / L4 conclusions are never PRs (report + issue draft)",
	"lab switches need lab: true and data_class: synthetic (tier lab and gate.lab_bypass also mode pr); verify.hold / within the same",
}
