package server

// The switch registry (architecture v2 step 6, switch cleanup 3 of 3; design §7.5): every behaviour switch of
// remedy.yaml in one table, with its status, its owner and — for a switch nobody has measured yet — the date by which
// it must be decided (made a default, kept as an option, or removed with its code).
//
//	default     the behaviour is on unless the config turns it off; the switch stays so it can be turned off
//	option      a real configuration choice (data class, environment, cost, lab, storage): stays as it is
//	unverified  never measured, or waiting for its measurement: a config that turns it on gets a WARN line at load;
//	            past its expiry the test suite fails until it is decided
//
// A test (switches_test.go) walks the Config type: every boolean key and every block (a pointer section, nil = off)
// must be in Switches or in notSwitches, so a new switch cannot be added without an entry. `remedy switches` prints
// the table with the counts per status.

import (
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
)

// SwitchStatus: what is decided about a switch.
type SwitchStatus string

const (
	SwitchDefault    SwitchStatus = "default"
	SwitchOption     SwitchStatus = "option"
	SwitchUnverified SwitchStatus = "unverified"
)

// SwitchStatuses: every status, in print order.
var SwitchStatuses = []SwitchStatus{SwitchDefault, SwitchOption, SwitchUnverified}

// Switch: one entry of the registry.
type Switch struct {
	Key     string   // yaml key path, e.g. verify.cure
	Aliases []string // other key paths of the same setting (safety_policy.*, a block's enabled)
	Status  SwitchStatus
	Owner   string
	Expires string // unverified only: YYYY-MM-DD, the last day it may stay undecided
	What    string
	// On: this config turns the switch on (unverified only: the load-time warning; read after check, so the
	// safety_policy items are already mapped onto their old keys).
	On func(*Config) bool
}

const (
	switchOwner = "maintainers"
	// expiry of the unverified switches set on 2026-12-15 (user's decision, SWITCH-FATES v0.1)
	unverifiedUntil = "2027-01-31"
	whyFirst        = "first version, never measured"
	whyBigTest      = "measured at the big test"
	whyClosedLoop   = "measured at the closed loop"
)

func unverified(key, what, why string, on func(*Config) bool, aliases ...string) Switch {
	return Switch{Key: key, Aliases: aliases, Status: SwitchUnverified, Owner: switchOwner, Expires: unverifiedUntil, What: what + " (" + why + ")", On: on}
}

func option(key, what string, aliases ...string) Switch {
	return Switch{Key: key, Aliases: aliases, Status: SwitchOption, Owner: switchOwner, What: what}
}

func onByDefault(key, what string, aliases ...string) Switch {
	return Switch{Key: key, Aliases: aliases, Status: SwitchDefault, Owner: switchOwner, What: what}
}

// Switches: the registry.
var Switches = []Switch{
	// unverified: first-version features never measured
	unverified("consistency", "symptom / action consistency check before a PR", whyFirst, func(c *Config) bool { return c.Consistency != nil }),
	unverified("horizontal_scan", "after a verified fix, scan other workloads for the same defect", whyFirst, func(c *Config) bool { return c.HorizontalScan != nil }),
	unverified("gate.op_precision", "per-op precision gate over a recent window", whyFirst, func(c *Config) bool { return c.Gate.OpPrecision != nil }, "safety_policy.op_precision"),
	unverified("propose.partial_revert", "revert only the commit's changes inside the fix surface", whyFirst, func(c *Config) bool { return c.Propose.PartialRevert }),
	// unverified: waiting for the big test
	unverified("restart_limit.repeat", "repeat-fix limit, then the escalation ladder", whyBigTest, func(c *Config) bool { return c.RestartLimit != nil && c.RestartLimit.Repeat != nil }, "safety_policy.repeat"),
	unverified("restart_limit.storm", "storm bound: PRs of one namespace within a window, any action on any object, then a human (A3)", whyBigTest, func(c *Config) bool { return c.RestartLimit != nil && c.RestartLimit.Storm != nil }, "safety_policy.storm"),
	unverified("restart_limit.intensity", "back off plugin calls that crash / time out repeatedly", whyBigTest, func(c *Config) bool { return c.RestartLimit != nil && c.RestartLimit.Intensity != nil }, "safety_policy.intensity"),
	unverified("pipeline.arbitration", "conservative: later stages run too, a differing conclusion is a report-only conflict", whyBigTest, func(c *Config) bool { return c.Pipeline != nil && c.Pipeline.Arbitration == "conservative" }),
	unverified("differential", "model-free differential diagnosis trees", whyBigTest, func(c *Config) bool { return c.Differential != nil && c.Differential.Enabled }, "differential.enabled"),
	unverified("dep_localization", "dependency-graph localization, model-free", whyBigTest, func(c *Config) bool { return c.DepLocalization != nil }),
	unverified("knowledge_runtime.shadow", "model-free stages choose among active entries only; shadow entries are evaluated and recorded, never conclude; demoted ones are not evaluated", whyFirst, func(c *Config) bool { return c.KnowledgeRuntime != nil && c.KnowledgeRuntime.Shadow }),
	// unverified: waiting for the closed loop
	unverified("verify.discriminating", "verify checks that already held at detection are not evidence", whyClosedLoop, func(c *Config) bool { return c.Verify.Discriminating }),
	unverified("gate.cold_start", "a model conclusion stopped only for too few samples whose fix reverts the platform-found commit becomes a low-trust draft PR; merges become labels (1 in 5 audited)", whyClosedLoop, func(c *Config) bool { return c.Gate.ColdStart }, "safety_policy.accuracy_gate.cold_start"),
	unverified("gate.exclude_rollout_cures", "rollout-only cures not counted accurate in the gate", whyClosedLoop, func(c *Config) bool { return c.Gate.ExcludeRolloutCures }),
	unverified("verify.trigger", "resolve only after the triggering alert stops firing", whyClosedLoop, func(c *Config) bool { return c.Verify.Trigger }),
	unverified("action_policy.revert_network_fields", "revert a commit that changed only the workload's own pod template network fields (hostAliases, dnsPolicy, dnsConfig, ports)", whyFirst, func(c *Config) bool { return c.ActionPolicy.RevertNetworkFields }, "safety_policy.revert_network_fields"),
	unverified("dead_letter", "intake: unparseable pushes to a dead-letter file (redacted excerpt), unmapped alerts counted and listed per round", whyFirst, func(c *Config) bool { return c.DeadLetter != nil }),
	unverified("dead_letter.max_failures", "incidents: a step that keeps failing (error, panic, timeout, pass_max) is counted on the incident; at max_failures within window it is parked report-only for a human and never proposed", whyFirst, func(c *Config) bool { return c.DeadLetter != nil && c.DeadLetter.MaxFailures > 0 }),
	unverified("intake.merge", "a re-fire within reflap_window of its previous incident's end borrows that incident's diagnosis when it had no fix (no model call, report only)", whyFirst, func(c *Config) bool { return c.Intake.Merge != nil }),
	unverified("intake.storm", "under an alert storm: new incidents collected before the root-first order, diagnoses capped per admission round, repeated webhook deliveries merged in the inbox; storm lines and metrics", whyFirst, func(c *Config) bool { return c.Intake.Storm != nil }),
	unverified("verify.fallback", "a proposal with no verify spec from its diagnosis or verify.defaults is checked by its triggering alert stopping plus workload health instead of being report-only", whyFirst, func(c *Config) bool { return c.Verify.Fallback != nil }),
	unverified("verify.revert_review", "the regression watch's reverts are reviewed after a settle period: new alerts still firing or the symptom back = a wrong revert, recorded in the ledger, the fix may be proposed again once", whyFirst, func(c *Config) bool { return c.Verify.RevertReview != nil }),
	unverified("knowledge_policy.dormant", "a demotion names its replacement (or none); remedy knowledge retest replays dormant (demoted) rules on recent ledger cases and wakes them to shadow where they would now be right and the active path failed", whyFirst, func(c *Config) bool { _, on := c.DormantPolicy(); return on }),
	unverified("live_actions", "SYNTHETIC ONLY: after a diagnosis without a platform change, the model names one live op (restart, exec, k8s-delete, k8s-patch), applied directly and verified", whyFirst, func(c *Config) bool { return c.LiveActions != nil }),
	unverified("live_actions.exec_evidence", "SYNTHETIC ONLY: the source exec (a command in a container) for the diagnosis and cause checks", whyFirst, func(c *Config) bool { return c.LiveActions != nil && c.LiveActions.ExecEvidence }),
	unverified("free_repair", "SYNTHETIC ONLY: after a diagnosis without a platform change, a free repair session (the model runs any command in the lane's sandboxed shell), then verified; contamination marked", whyFirst, func(c *Config) bool { return c.FreeRepair != nil }),
	unverified("free_repair.exec_evidence", "SYNTHETIC ONLY: the source exec for the diagnosis and cause checks", whyFirst, func(c *Config) bool { return c.FreeRepair != nil && c.FreeRepair.ExecEvidence }),
	unverified("recent_change.revived_replicasets", "a ReplicaSet scaled up again (a rollout to a pod template run before) counts as the rollout of the commit before it", whyFirst, func(c *Config) bool { return c.RecentChange != nil && c.RecentChange.RevivedReplicaSets }),
	unverified("action_policy.revert_upstream", "revert-change may undo the commit of the upstream workload the platform's facts name (same namespace and repository)", whyFirst, func(c *Config) bool { return c.ActionPolicy.RevertUpstream }),

	// default: on unless turned off
	// on by default where their facts are configured, off (no error) where not (2026-12-17, defaults.go)
	onByDefault("action_policy.revert_only_cause", "revert a commit only when it removes just the cause (with workload_spec)", "safety_policy.revert_only_cause"),
	onByDefault("action_policy.revert_recent_commit", "model-free: revert the alerting workload's most recent repository commit when its fields fit the symptom's family (stage recent_commit; with recent_change and workload_spec)"),
	onByDefault("verify.revert_cause", "a resolved revert-change records a cause check when the culprit commit's change is gone from the live workload (with kube_state and workload_spec)"),
	// on by default, no facts needed (2026-12-17, A6 switch cleanup; defaults.go)
	onByDefault("verify.cure", "a resolution records what it rests on: cause_removed (a cause check held) or rollout (the fix only replaced pods); learning and the knowledge statistics leave rollout cures out"),
	onByDefault("domain.enabled", "triage, then domain experts before the AI diagnosis (with an ai section)"),
	onByDefault("domain.triage", "false = every expert on every incident (the comparison arm)"),
	onByDefault("ai.evidence_trace", "record the context documents given / cited in each run"),
	onByDefault("cascade.hold", "root-first holding of pure service-level incidents"),
	onByDefault("cascade.correlate", "same-workload SLO alerts share one diagnosis"),
	onByDefault("propose.issues", "code-level conclusions carry an issue draft in the report"),
	onByDefault("logs.ai", "the model may query the logs"),
	onByDefault("traces.ai", "the model may query traces"),
	onByDefault("regression.gitops", "regression fixtures include the gitops tree"),

	// option: real configuration choices
	option("ai", "the model stage behind the rules"),
	option("ai.escalate", "a second, stronger model for unsettled incidents (cost / privacy)"),
	option("ai.escalate.local", "the escalation command runs a local model"),
	option("ai.escalate.cloud_ok", "incident data may go to a cloud model (personal environments only)"),
	option("ai.runs_dir", "keep AI run transcripts"),
	option("ai.template_fixes", "pr | suggest: model-filled template fixes as PR or in the report only"),
	option("domain.experts", "which domain experts run"),
	option("domain.mode", "gate | prompt | both: how the look-alike checklists are given"),
	// decided 2026-12-17 (A6 switch cleanup, research/2026-12-17-a6-switches): kept, off by default
	option("observability_gap", "which side an absent SLI is wrong on; report only unless open_prs (fired in 21 of 46 zoo runs, report only, no effect on the incident; the manual command and the SLO repair plugin use it)"),
	option("verify.regression_lag_aware", "the regression watch waits out the original fault's lag (SLO burn alerts, alerts pending since the symptom, the upstream workload of a revert); measured 2026-12-16, too few reverts to decide: kept off"),
	option("kube_state.without", "leave evidence parts out (blocked / strays): an ablation instrument (ZOO_EVIDENCE=off), not a behaviour to adopt"),
	option("ledger.cases", "every outcome is recorded with its case (the symptom with the platform's facts, marked with data_class) for learning from symptom facts: storage / data class, like regression and trace"),
	option("vocab", "where vocabulary: v1 | v0.2 | v0.3"),
	option("workload_spec", "give the diagnoser the rendered workload"),
	option("recent_change.baseline_markers", "commit lines that mark a reset to a known baseline (environment data)"),
	option("verify.workload_health", "resolve only while the workload has no other symptom (default: with verify.trigger)"),
	option("verify.regression_watch", "new alerts after a live fix mark it regressed (default: with verify.trigger)"),
	option("gate.lab_bypass", "LAB ONLY: bypass the accuracy gate"),
	option("lab", "LAB ONLY: marks a throwaway environment"),
	option("action_policy.tier", "default | lab (LAB ONLY)", "safety_policy.tier"),
	option("action_policy.allow", "allow-list of actions", "safety_policy.allow"),
	option("action_policy.allow.needs_human", "a fix with fields a human must fill is report-only", "safety_policy.allow.needs_human"),
	option("safety_policy", "the safety rules' parameters in one versioned section"),
	option("safety_policy.cluster_wide_reads", "kube_state reads outside the namespace (default by data class)"),
	option("pipeline.diagnose", "order of the diagnosis stages"),
	option("pipeline.arbitrate_model", "under conservative arbitration the model also runs after a conclusion"),
	option("dep_localization.where", "suspect | caller: place of the conclusion"),
	option("trace", "record each diagnosis's inputs / outputs for replay", "trace.enabled"),
	option("regression", "closed incidents → replay fixtures (data class)"),
	option("horizontal_scan.open_prs", "LAB ONLY: scan findings become incidents / PRs"),
	option("observability_gap.open_prs", "definition-side change PRs"),
	option("db_observe.free_sql", "SYNTHETIC ONLY: the model writes its own read-only SQL"),
	option("db_observe.raw", "SYNTHETIC ONLY: unmasked literals, higher caps"),
	option("kube_objects.broad", "SYNTHETIC ONLY: any kind, cluster-wide reads"),
	option("kube_objects.raw", "SYNTHETIC ONLY: lines not cut"),
	option("kube_objects.extra_kinds", "more readable kinds, e.g. custom resources"),
}

// notSwitches: blocks the walk in switches_test.go finds that are not behaviour switches — evidence sources and
// intake (what the instance can see), parameter groups and containers of registered switches.
var notSwitches = map[string]string{
	"intake.alerts":               "symptom source",
	"intake.review":               "symptom source",
	"recent_change":               "evidence source",
	"signals":                     "evidence source",
	"db_state":                    "evidence source",
	"activity":                    "evidence source",
	"siblings":                    "evidence source",
	"logs":                        "evidence source",
	"traces":                      "evidence source",
	"kube_objects":                "evidence source",
	"db_observe":                  "evidence source",
	"external_actors":             "evidence source",
	"kube_state":                  "evidence source",
	"domain":                      "container of domain.*",
	"restart_limit":               "container of restart_limit.repeat / intensity",
	"pipeline":                    "container of pipeline.*",
	"knowledge_runtime":           "container of knowledge_runtime.shadow (and its overrides file)",
	"supervise":                   "parameters: per-kind timeouts",
	"safety_policy.accuracy_gate": "parameters: window / min_samples / threshold",
	"knowledge_policy":            "parameters: the knowledge loop's thresholds (read by offline commands only)",
	"knowledge_policy.candidate":  "parameters: min_verified_cases / distinct_signatures",
	"knowledge_policy.screen":     "parameters: max_false_fires",
	"knowledge_policy.promote":    "parameters: consecutive_correct",
	"knowledge_policy.demote":     "parameters: shadow_failures / demoted_failures / window",
	"observability_gap.callers":   "part of observability_gap",
	"live_actions.verify":         "parameters: the live ops' check (source / within / hold)",
	"free_repair.verify":          "parameters: the free repair's check (source / within / hold)",
}

// unverifiedOn: the unverified switches this config turns on.
func (c *Config) unverifiedOn() []Switch {
	var out []Switch
	for _, s := range Switches {
		if s.Status == SwitchUnverified && s.On != nil && s.On(c) {
			out = append(out, s)
		}
	}
	return out
}

// warnUnverified: one WARN line per unverified switch the config turns on (no behaviour change).
func (c *Config) warnUnverified(log *slog.Logger) {
	for _, s := range c.unverifiedOn() {
		log.Warn("unverified switch on: not measured yet, to be decided by its expiry", "switch", s.Key, "expires", s.Expires, "owner", s.Owner)
	}
}

// SwitchCounts: entries per status.
func SwitchCounts() map[SwitchStatus]int {
	n := map[SwitchStatus]int{}
	for _, s := range Switches {
		n[s.Status]++
	}
	return n
}

// ExpiredSwitches: unverified switches whose expiry lies before today (in UTC).
func ExpiredSwitches(now time.Time) []Switch {
	today := now.UTC().Format(time.DateOnly)
	var out []Switch
	for _, s := range Switches {
		if s.Status == SwitchUnverified && s.Expires < today {
			out = append(out, s)
		}
	}
	return out
}

// SwitchTable: the registry as text, grouped by status, with the counts.
func SwitchTable() string {
	n := SwitchCounts()
	out := fmt.Sprintf("# switches: %d (default %d, option %d, unverified %d)\n", len(Switches), n[SwitchDefault], n[SwitchOption], n[SwitchUnverified])
	for _, st := range SwitchStatuses {
		out += fmt.Sprintf("\n## %s (%d)\n", st, n[st])
		var rows []Switch
		for _, s := range Switches {
			if s.Status == st {
				rows = append(rows, s)
			}
		}
		slices.SortStableFunc(rows, func(a, b Switch) int { return strings.Compare(a.Key, b.Key) })
		for _, s := range rows {
			line := s.Key
			if len(s.Aliases) > 0 {
				line += fmt.Sprintf(" (also %v)", s.Aliases)
			}
			if s.Expires != "" {
				line += "  expires " + s.Expires
			}
			out += fmt.Sprintf("- %s  [%s]  %s\n", line, s.Owner, s.What)
		}
	}
	return out
}
