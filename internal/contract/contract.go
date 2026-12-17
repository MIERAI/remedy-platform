// Package contract: the versioned wire types between remedy-platform's parts (docs/design.md §6, §7).
//
// These structs are the source of truth; contracts/*.schema.json mirror them and a test keeps the two
// in sync. Rules for changing them (design §0.3): a minor change only adds optional fields; anything
// else is a new schema version (symptom/v2 ...) introduced in two steps.
package contract

import "time"

// ContractVersion: the minor version of the v1 contracts as a whole. The wire schema ids stay "<name>/v1"; the
// minor version only grows by additions (optional fields, new enum values) and is listed in CHANGELOG.md.
//
//	1.0  v0.1.0
//	1.1  outcome.verified, outcome state "regressed", diagnosis.target, rule.target, annotations remedy.eval_at /
//	     remedy.eval_pinned
//	1.2  conclusion.where, conclusion.origin, proposal.where
//	1.3  diagnosis.entry, proposal.diagnosis.entry, outcome.entry (the knowledge entry "<id>@<version>" behind a
//	     conclusion; architecture v2 A4). outcome.cure and conclusion.culprit_object came in under 1.2 without a bump.
//	1.4  rule.knowledge (the knowledge/v1 envelope of a rule file; architecture v2 A4)
//	1.5  diagnosis.shadow, outcome.shadow (what shadow knowledge entries would have concluded; informational)
//	1.6  outcome.shared_from (the incident whose diagnosis an incident shares), knowledge provenance.incidents and the
//	     screening's result fields (remedy knowledge screen)
//	1.7  diagnosis.gate_tier, outcome.data_class / gate_bypassed / label_source / merge_verdict (the accuracy gate's
//	     cold start, design §5)
//	1.8  outcome states "revert-wrong" / "revert-confirmed" (the revert review, verify.revert_review, design §6.41),
//	     recorded under their own ledger key <incident>.review
//	1.9  knowledge history[].replacement (the entry that stands in for a demoted one, knowledge_policy.dormant,
//	     design §7.6)
//
// A consumer built against an older minor version ignores unknown fields and treats an unknown outcome state as
// unresolved: the incident is not closed, the fix is not counted as effective (design §0「版本化契约」).
const ContractVersion = "1.9"

// Schema identifiers. Every top-level document carries one in its "schema" field.
const (
	SchemaSymptom   = "symptom/v1"
	SchemaDiagnosis = "diagnosis/v1"
	SchemaProposal  = "proposal/v1"
	SchemaOutcome   = "outcome/v1"
	SchemaCase      = "case/v1"
	SchemaRule      = "rule/v1"
	SchemaPlugin    = "plugin/v1"
)

// Layer: where a fix belongs (design §3). Higher layers reuse the experience more widely.
type Layer string

const (
	L0NoFix   Layer = "L0" // external cause / known and accepted: record only
	L1Config  Layer = "L1" // resources and configuration (GitOps)
	L2Spec    Layer = "L2" // the specification (api-factory design book)
	L3Code    Layer = "L3" // code outside the spec: issue + failing test
	L4Factory Layer = "L4" // a pattern-level fix in the factory itself (issue, a human does it)
)

// Target: the thing that shows the symptom.
type Target struct {
	// Kind: factory-api | k8s-workload | site | generic. Context plugins may refine it
	// (e.g. a k8s-workload that serves factory APIs becomes factory-api for those APIs).
	Kind      string            `json:"kind"`
	Name      string            `json:"name,omitempty"`      // workload / site name
	Namespace string            `json:"namespace,omitempty"` // k8s namespace when relevant
	API       string            `json:"api,omitempty"`       // factory API id, e.g. inventory.adjust-stock
	Repo      string            `json:"repo,omitempty"`      // where fixes for this target go (forge repo id)
	Labels    map[string]string `json:"labels,omitempty"`
}

// Symptom: something observable went wrong (from slo-platform alerts, scans, or a human).
type Symptom struct {
	Schema      string            `json:"schema"` // symptom/v1
	ID          string            `json:"id"`
	Fingerprint string            `json:"fingerprint"` // same underlying problem → same fingerprint (dedupe)
	Kind        string            `json:"kind"`        // latency-burn | availability-burn | data-anomaly | write-rejected | output-violation | probe-failure | custom
	Target      Target            `json:"target"`
	Source      string            `json:"source"` // alertmanager | scan | manual | case
	StartsAt    time.Time         `json:"starts_at"`
	EndsAt      *time.Time        `json:"ends_at,omitempty"` // set when the source says it resolved
	Summary     string            `json:"summary,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

// Evidence: one fact obtained by a read-only query. Only aggregates (ratios, quantiles, counts) or
// short excerpts go here — never keys or raw records (design §9).
type Evidence struct {
	Name   string    `json:"name"`
	Source string    `json:"source"`           // source plugin name: prometheus | bundle | case | ...
	Query  string    `json:"query"`            // the query as executed (after templating)
	Window string    `json:"window,omitempty"` // e.g. 1h, 7d
	Value  *float64  `json:"value,omitempty"`  // numeric result (scalar or the max over returned series)
	Text   string    `json:"text,omitempty"`   // non-numeric result (short)
	At     time.Time `json:"at"`
}

// Claim: a piece of evidence as claimed by a diagnoser, plus the platform's re-check (design §4.2).
type Claim struct {
	Evidence  Evidence `json:"evidence"`
	Expect    string   `json:"expect,omitempty"` // condition the diagnoser says holds, e.g. ">= 0.8", "contains connection refused"
	Rechecked bool     `json:"rechecked"`        // the platform re-ran the query itself
	Holds     bool     `json:"holds"`            // after re-check: the condition holds on the platform's own result
	Note      string   `json:"note,omitempty"`   // why it does not hold, etc.
}

// UnverifiedNote starts the Note of a claim that could not be evaluated (not refuted) and supports nothing.
const UnverifiedNote = "unverified"

// Hypothesis: a candidate cause with the claims supporting it.
type Hypothesis struct {
	Statement string  `json:"statement"`
	Claims    []Claim `json:"claims"`
	Accepted  bool    `json:"accepted"` // all claims re-checked and holding
}

// FixSpec: a structured change, landed by a fixer plugin (never a free-form diff from a model).
type FixSpec struct {
	Plugin     string         `json:"plugin"`                // api-factory | gitops | issue
	Op         string         `json:"op"`                    // plugin-defined, from the plugin's capabilities (e.g. set, append-example, add-rule, add-domain-value, open-issue)
	File       string         `json:"file,omitempty"`        // target file inside the target repo (plugins may resolve it from context)
	Path       string         `json:"path,omitempty"`        // field path inside the file
	Value      any            `json:"value,omitempty"`       // new value for set-like ops
	Fields     map[string]any `json:"fields,omitempty"`      // op-specific payload (e.g. an example's 输入/前提数据)
	NeedsHuman []string       `json:"needs_human,omitempty"` // fields a human must fill before merge (e.g. 结果)
}

// VerifySpec: how to confirm, after the fix is live, that the symptom is gone (design §6.3).
type VerifySpec struct {
	Source string `json:"source"`         // source plugin name
	Query  string `json:"query"`          // templated like rule evidence
	Expect string `json:"expect"`         // e.g. "< 0.5"
	Within string `json:"within"`         // e.g. 7d: deadline after the fix goes live
	Hold   string `json:"hold,omitempty"` // how long the condition must hold continuously (default: 1h)
	// Cause: a signal of the cause itself, not the symptom (a leak: heap growth rate). Resolved needs the
	// symptom query AND this to hold; the symptom gone while the cause persists → mitigated.
	Cause *VerifyCheck `json:"cause,omitempty" yaml:"cause,omitempty"`
	// Mitigation: the fix only buys time (a larger memory limit for a leak). Its best outcome is
	// mitigated, never resolved: once the symptom has held, the incident is re-diagnosed for the cause.
	Mitigation bool `json:"mitigation,omitempty" yaml:"mitigation,omitempty"`
}

// VerifyCheck: an extra condition evaluated with the verify query.
type VerifyCheck struct {
	Source string `json:"source"`
	Query  string `json:"query"`
	Expect string `json:"expect"`
}

// TrackMitigation: the mitigation track of an incident (design §6.7). A mitigation is a fast, generic
// change that restores service (rollback, scale-out, a larger memory limit) without addressing the
// cause; it never closes the incident. "" is the root-fix track (the existing flow).
const TrackMitigation = "mitigation"

// Mitigation: the mitigation a diagnoser proposes next to (not instead of) the root fix. It may exist
// whatever the root layer is (L3 code, or a root fix the platform cannot land) — but never for L0.
type Mitigation struct {
	Fix    FixSpec     `json:"fix"`
	Verify *VerifySpec `json:"verify,omitempty"` // nil = the platform default for the op (always Mitigation: true)
	Why    string      `json:"why,omitempty"`    // why mitigate now, from platform facts (e.g. the recent rollout)
	// ReportOnly: the mitigation must not become a PR (its own accuracy gate, a missing platform fact);
	// it is still shown in reports. Independent of Diagnosis.ReportOnly (the root track).
	ReportOnly bool   `json:"report_only,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

// RuleMitigation: a rule's mitigation template (templated like the rule's fix and verify).
type RuleMitigation struct {
	Fix    FixSpec     `json:"fix" yaml:"fix"`
	Verify *VerifySpec `json:"verify,omitempty" yaml:"verify,omitempty"`
	Why    string      `json:"why,omitempty" yaml:"why,omitempty"`
}

// Recent-change context (design §6.7): target labels set by the recentchange context provider, read
// by rules ($label_remedy_change_lead_seconds ...) and by the platform's check of a rollback mitigation.
const (
	LabelChange          = "remedy_change"              // image | restart | rollout (the origin part) | none
	LabelChangeLead      = "remedy_change_lead_seconds" // symptom start − change time, whole seconds (may be < 0)
	LabelChangeContainer = "remedy_change_container"    // the container whose image changed
	LabelChangeImageFrom = "remedy_change_image_from"   // image before the change (repo:tag)
	LabelChangeImageTo   = "remedy_change_image_to"     // image after the change (repo:tag)
	LabelChangeTagFrom   = "remedy_change_tag_from"     // tag (or digest) part of image_from
	LabelChangeTagTo     = "remedy_change_tag_to"       // tag (or digest) part of image_to
	LabelChangeImage     = "remedy_change_image"        // "1" when the image changed, else "0" (for rule matches)
	// AnnotationRecentChange: the same as text for the AI diagnoser (document recent_change).
	AnnotationRecentChange = "remedy.recent_change"
	// Repository commits (workloadspec, from the gitops repo's history): the newest commit committed at or before the
	// symptom start that changed how the target renders; absent = the repository was not looked at.
	LabelRepoCommit        = "remedy_repo_commit"              // 12-hex short hash, or "none" (no such commit found)
	LabelRepoCommitLead    = "remedy_repo_commit_lead_seconds" // symptom start − commit time, whole seconds (≥ 0)
	LabelRepoCommitSubject = "remedy_repo_commit_subject"      // the commit's subject line
	LabelRepoCommitFiles   = "remedy_repo_commit_files"        // files it changed, comma-separated
	// LabelRepoCommitPaths: the workload fields it changed (names only: "containers[web].env[WORK_TIME]", "replicas";
	// comma-separated, at most 300 characters). Absent = the commit's render could not be compared.
	LabelRepoCommitPaths = "remedy_repo_commit_paths"
	// LabelRepoCommitOthers: the other objects it changed that a revert of the workload's change would also have to
	// undo ("Kind/name", comma-separated, at most 300 characters; a Secret, a NetworkPolicy, another workload ...).
	// Empty with the paths label present = a single-workload change.
	LabelRepoCommitOthers = "remedy_repo_commit_others"
	// LabelChangeGitops (recentchange, from the labels above and its own rollout finding): "1" = a commit changed the
	// target, a rollout followed it and both lie within the lookback before the symptom; "0" = the repository was looked
	// at and that does not hold; absent = no repository fact.
	LabelChangeGitops = "remedy_change_gitops"
)

// AnnotationTried: symptom annotation carrying JSON []PreviousFix when an incident is re-diagnosed.
const AnnotationTried = "remedy.tried"

// Evaluation time (design §4.2「证据的时刻」): the moment a diagnosis looks at the system. The server sets
// AnnotationEvalAt (RFC3339, UTC) when it starts diagnosing an incident; queries without an explicit time (AI
// queries and claims, rule evidence, "now" context facts) are evaluated then, not at the alert's start — a
// pod-not-ready alert starts seconds after the pod was created, before the fault shows. A symptom that already
// carries AnnotationEvalAt when it is handed in (a replay, a manual symptom) is pinned: the server marks it with
// AnnotationEvalPinned and keeps that time for the first diagnosis, so a replay sees the same instant as live.
const (
	AnnotationEvalAt     = "remedy.eval_at"
	AnnotationEvalPinned = "remedy.eval_pinned"
)

// EvalAt: the symptom's evaluation time; zero when none was set (offline cases, eval bundles: callers fall back
// to StartsAt).
func EvalAt(s Symptom) time.Time {
	v := s.Annotations[AnnotationEvalAt]
	if v == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

// PreviousFix: a fix already tried for an incident and what happened after it went live. Fed back into
// re-diagnosis so the diagnoser does not repeat it and reconsiders the cause.
type PreviousFix struct {
	Proposal string `json:"proposal"`
	Category string `json:"category,omitempty"`
	Layer    Layer  `json:"layer,omitempty"`
	Cause    string `json:"cause,omitempty"`  // the cause that fix assumed
	Change   string `json:"change,omitempty"` // short: what was changed
	Outcome  string `json:"outcome"`          // not-effective | mitigated | rejected
	Note     string `json:"note,omitempty"`   // what verification observed
	Track    string `json:"track,omitempty"`  // "" = root fix, mitigation = the mitigation track
}

// Conclusion: the diagnoser's verdict.
type Conclusion struct {
	Cause      string  `json:"cause"`
	Category   string  `json:"category"` // stable category id used for accuracy accounting (design §5), e.g. hotspot, cpu-saturation
	Layer      Layer   `json:"layer"`
	Confidence float64 `json:"confidence,omitempty"` // AI only, 0..1; rules leave it 0
	// Where / Origin (1.2, optional): the two axes of the cause — where the fault is (startup_config,
	// runtime_config, resources, probe, …) and how it got there (gitops_change, out_of_band, external, no_change,
	// unknown); internal/decide lists the values. Category stays required: a consumer that only knows 1.1 keeps
	// working, and the category of a two-axis conclusion maps to a 1.1 category (axisrules.LegacyNameFor, by its where).
	Where  string `json:"where,omitempty"`
	Origin string `json:"origin,omitempty"`
	// OriginModel / OriginSource (the platform's record of how Origin came about): the origin the model wrote ("" =
	// none) and where the final Origin comes from — model, category, repo (the repository commit and its rollout),
	// drift (a live object differs from the repository), facts (the model's value was not supported: unknown). Origin
	// is the platform's resolved value; these two keep the model's own, so the two can be scored apart.
	OriginModel  string `json:"origin_model,omitempty"`
	OriginSource string `json:"origin_source,omitempty"`
	// CulpritObject (optional; written only with the where vocabulary v0.2 or later, remedy.yaml vocab): the one object
	// whose removal or restore cures the fault, "<Kind>/<namespace>/<name>" ("-" as the namespace of a cluster-level
	// object, e.g. ValidatingAdmissionPolicy/-/require-label, Node/-/worker-1). "" = not known. A record, never read by a decision.
	CulpritObject string `json:"culprit_object,omitempty"`
}

// AICall: one model call made for an incident (design §5「费用」).
type AICall struct {
	At      time.Time `json:"at"`
	Model   string    `json:"model"`
	Purpose string    `json:"purpose,omitempty"` // diagnose | escalate | revise
	// Start: the first call of a diagnosis run (what ai.max_per_day counts).
	Start     bool    `json:"start,omitempty"`
	TokensIn  int     `json:"tokens_in,omitempty"`
	TokensOut int     `json:"tokens_out,omitempty"`
	USD       float64 `json:"usd,omitempty"`
	Seconds   float64 `json:"seconds,omitempty"`
}

// Cost: the model calls behind a diagnosis (Diagnosis.Cost), or all of an incident's (Outcome.Cost, cumulative).
type Cost struct {
	USD       float64  `json:"usd"`
	TokensIn  int      `json:"tokens_in,omitempty"`
	TokensOut int      `json:"tokens_out,omitempty"`
	Calls     []AICall `json:"calls,omitempty"`
}

// Add: c plus o's calls (nil-safe; returns a new value).
func (c *Cost) Add(o *Cost) *Cost {
	if o == nil || len(o.Calls) == 0 && o.USD == 0 {
		return c
	}
	out := &Cost{}
	for _, x := range []*Cost{c, o} {
		if x == nil {
			continue
		}
		out.USD += x.USD
		out.TokensIn += x.TokensIn
		out.TokensOut += x.TokensOut
		out.Calls = append(out.Calls, x.Calls...)
	}
	return out
}

// CostOf: the calls summed.
func CostOf(calls []AICall) *Cost {
	if len(calls) == 0 {
		return nil
	}
	c := &Cost{Calls: calls}
	for _, x := range calls {
		c.USD += x.USD
		c.TokensIn += x.TokensIn
		c.TokensOut += x.TokensOut
	}
	return c
}

// Diagnosis: the output of the diagnose step (rule or AI).
type Diagnosis struct {
	Schema  string `json:"schema"` // diagnosis/v1
	ID      string `json:"id"`
	Symptom string `json:"symptom"` // symptom id
	By      string `json:"by"`      // rule | ai | human
	Rule    string `json:"rule,omitempty"`
	Model   string `json:"model,omitempty"`
	// Entry: the knowledge entry behind the conclusion, "<id>@<version>" (the ids of remedy knowledge list): a rule, a
	// differential tree. "" = none applies (the model, a stage that is code, no conclusion). Informational: nothing
	// decides on it (architecture v2 A4, design §7.6).
	Entry string `json:"entry,omitempty"`
	// Shadow: what knowledge entries in shadow (or a demoted one that reached the kernel) would have concluded for this
	// symptom instead of concluding (knowledge_runtime.shadow, design §7.6). Informational: nothing decides on it.
	Shadow []Shadow `json:"shadow,omitempty"`
	// Source: "" = diagnosed by this incident's own run; "correlated:<incident id>" = the diagnosis of the lead incident of
	// the same workload, copied (no model call, no cost, no fix of its own) — see internal/server/correlate.go.
	Source     string       `json:"source,omitempty"`
	Hypotheses []Hypothesis `json:"hypotheses,omitempty"`
	Conclusion *Conclusion  `json:"conclusion,omitempty"` // nil = no conclusion (no rule matched and AI found nothing verifiable)
	Excludes   []string     `json:"excludes,omitempty"`   // fixes explicitly ruled out (go into the PR body)
	Fix        *FixSpec     `json:"fix,omitempty"`        // nil for L0 or report-only
	Verify     *VerifySpec  `json:"verify,omitempty"`
	Mitigation *Mitigation  `json:"mitigation,omitempty"` // the mitigation track (design §6.7); nil = none
	// Target: the entity the cause is in, when it is not (only) the symptom's target — the Service that misroutes, the
	// drifted Deployment, the dependency scaled to zero. Recorded with every diagnosis, PR or not (report-only
	// consumers otherwise see only the symptom's service). nil = the symptom's target.
	Target     *Target   `json:"target,omitempty"`
	ReportOnly bool      `json:"report_only,omitempty"` // true = do not open a PR (accuracy gate, ambiguous cause, ...)
	Reason     string    `json:"reason,omitempty"`      // why report-only / why no conclusion
	Cost       *Cost     `json:"cost,omitempty"`        // AI: the model calls of this diagnosis
	At         time.Time `json:"at"`
	// GateTier: how the accuracy gate let this diagnosis through, when not by its record (contract 1.7):
	// GateTierLabBypass (gate.lab_bypass turned its report-only answer into a PR) or GateTierColdStart (a low-trust
	// draft PR because the category has too few samples, gate.cold_start). "" = the gate's own answer (or not gated).
	GateTier string `json:"gate_tier,omitempty"`
}

// Diagnosis.GateTier values.
const (
	GateTierLabBypass = "lab_bypass"
	GateTierColdStart = "cold_start"
)

// Shadow: the conclusion a shadow knowledge entry would have given, in summary (contract 1.5).
type Shadow struct {
	Entry    string `json:"entry"` // "<id>@<version>"
	Category string `json:"category,omitempty"`
	Where    string `json:"where,omitempty"`
	Origin   string `json:"origin,omitempty"`
	Culprit  string `json:"culprit,omitempty"` // conclusion.culprit_object, else the diagnosis's target "<kind>/<namespace>/<name>"
	Fix      string `json:"fix,omitempty"`     // "<plugin>/<op>"
}

// ShadowOf: the summary of d, the conclusion of the entry ref.
func ShadowOf(ref string, d Diagnosis) Shadow {
	s := Shadow{Entry: ref}
	if c := d.Conclusion; c != nil {
		s.Category, s.Where, s.Origin, s.Culprit = c.Category, c.Where, c.Origin, c.CulpritObject
	}
	if t := d.Target; s.Culprit == "" && t != nil {
		s.Culprit = t.Kind + "/" + t.Namespace + "/" + t.Name
	}
	if f := d.Fix; f != nil {
		s.Fix = f.Plugin + "/" + f.Op
	}
	return s
}

// DiagnosisRef: how a proposal was diagnosed (kept small inside the proposal).
type DiagnosisRef struct {
	By         string  `json:"by"`
	Rule       string  `json:"rule,omitempty"`
	Entry      string  `json:"entry,omitempty"` // Diagnosis.Entry
	Model      string  `json:"model,omitempty"`
	Confidence float64 `json:"confidence,omitempty"`
}

// Proposal: one fix, one PR (design §6.1; decided 2026-11-30).
type Proposal struct {
	Schema        string       `json:"schema"` // proposal/v1
	ID            string       `json:"id"`     // stable fingerprint: <category>/<target>/<hash of change>
	Incident      string       `json:"incident"`
	Diagnosis     DiagnosisRef `json:"diagnosis"`
	Category      string       `json:"category"`
	Where         string       `json:"where,omitempty"` // 1.2: the conclusion's where (decide), for verify defaults
	Layer         Layer        `json:"layer"`
	Cause         string       `json:"cause"`
	Target        Target       `json:"target"`
	Evidence      []Evidence   `json:"evidence"`
	Change        FixSpec      `json:"change"`
	ExcludedFixes []string     `json:"excluded_fixes,omitempty"`
	NeedsHuman    []string     `json:"needs_human,omitempty"`
	Verify        *VerifySpec  `json:"verify,omitempty"`
	PreviousFixes []string     `json:"previous_fixes,omitempty"` // earlier proposals for the same incident that were not effective
	Track         string       `json:"track,omitempty"`          // "" = root fix; mitigation = restores service, never resolves (§6.7)
	Why           string       `json:"why,omitempty"`            // mitigation: why mitigate now (platform facts)
	At            time.Time    `json:"at"`
}

// Outcome states (design §6.4).
const (
	OutcomeResolved     = "resolved"
	OutcomeNotEffective = "not-effective"
	OutcomeMitigated    = "mitigated" // symptom gone, cause still present (or the fix was a mitigation)
	OutcomeRejected     = "rejected"
	OutcomeNoFix        = "no-fix"
	OutcomeReportOnly   = "report-only"
	// OutcomeRegressed: after the fix went live the namespace got worse (new alerts held for the hold window): the
	// incident is re-diagnosed and a revert of the fix is proposed (design §6.3「合并后的回退检测」).
	OutcomeRegressed = "regressed"
	// OutcomeRevertWrong / OutcomeRevertConfirmed: the revert review (verify.revert_review, design §6.41) of a fix the
	// regression watch reverted, a settle period after the revert went live. Wrong: the new alerts went on after the
	// revert, or the incident's own symptom came back — the regression was not the fix's doing. Confirmed: the new
	// alerts stopped with the revert and the symptom stayed away. Recorded besides the regressed outcome, under
	// <incident>.review (LedgerKey); the statistics read a wrong one as "this regressed outcome is no failure".
	OutcomeRevertWrong     = "revert-wrong"
	OutcomeRevertConfirmed = "revert-confirmed"
)

// IsRevertReview: the state is a revert review's (OutcomeRevertWrong / OutcomeRevertConfirmed).
func IsRevertReview(state string) bool {
	return state == OutcomeRevertWrong || state == OutcomeRevertConfirmed
}

// ReviewKey: the incident and proposal a revert review is about ("<incident> <proposal>").
func (o Outcome) ReviewKey() string { return o.Incident + " " + o.Proposal }

// WrongReverts: the ReviewKeys of the revert reviews among outs that found the revert wrong. A regressed outcome with
// one of these keys was not the fix's failure: counters skip it.
func WrongReverts(outs []Outcome) map[string]bool {
	var w map[string]bool
	for _, o := range outs {
		if o.State == OutcomeRevertWrong {
			if w == nil {
				w = map[string]bool{}
			}
			w[o.ReviewKey()] = true
		}
	}
	return w
}

// Outcome: how an incident ended. Accumulated outcomes are the accuracy ledger (design §5, §6.3).
type Outcome struct {
	Schema   string `json:"schema"` // outcome/v1
	Incident string `json:"incident"`
	Proposal string `json:"proposal,omitempty"`
	Category string `json:"category,omitempty"`
	Layer    Layer  `json:"layer,omitempty"`
	By       string `json:"by,omitempty"` // rule | ai | human (who diagnosed)
	// Entry: the knowledge entry behind the diagnosis, "<id>@<version>" (Diagnosis.Entry); "" = none applies.
	Entry string `json:"entry,omitempty"`
	// SharedFrom: the incident whose diagnosis this one shares (a correlated incident of the same workload; contract
	// 1.6). Its entry and hits belong to that incident: knowledge statistics skip it.
	SharedFrom string `json:"shared_from,omitempty"`
	// Shadow: the diagnosis's shadow conclusions (Diagnosis.Shadow), for the knowledge statistics.
	Shadow []Shadow `json:"shadow,omitempty"`
	// Model: the pinned model id that made the diagnosis (By == ai). The accuracy gate keys AI samples
	// by it, so an escalation model's diagnoses never count for the primary model and vice versa.
	Model      string     `json:"model,omitempty"`
	State      string     `json:"state"`
	PR         string     `json:"pr,omitempty"`
	MergedAt   *time.Time `json:"merged_at,omitempty"`
	VerifiedAt *time.Time `json:"verified_at,omitempty"`
	Observed   *float64   `json:"observed,omitempty"`   // verify query result at decision time
	Human      string     `json:"human,omitempty"`      // human label of the diagnosis: correct | incorrect | unknown
	HumanNote  string     `json:"human_note,omitempty"` // the labeler's note (Note is the platform's own)
	Actual     string     `json:"actual,omitempty"`     // the category the labeler says it really was (with human: incorrect)
	Note       string     `json:"note,omitempty"`
	Track      string     `json:"track,omitempty"` // mitigation: the outcome of the mitigation track (its own accuracy key)
	Op         string     `json:"op,omitempty"`    // <plugin>/<op> of the proposal's change
	// Verified: the checks that held when the platform decided resolved (VerifiedSymptom … VerifiedHealth). A
	// resolution on the symptom alone can be a wrong fix that cleared a secondary alert (design §6.3), so only
	// one that also held a cause signal or the workload health check is trusted as a regression answer (§6.10).
	Verified []string  `json:"verified,omitempty"`
	Cost     *Cost     `json:"cost,omitempty"` // every model call made for the incident so far
	At       time.Time `json:"at"`

	// Cure (verify.cure; "" = not recorded): what the resolution rests on — CureCauseRemoved (a check of the cause
	// itself held: VerifiedCause) or CureRollout (the fix replaced the target's pods / changed their template, and no
	// check of the cause held: the symptom may have gone with the old pods, whatever the cause was).
	Cure string `json:"cure,omitempty"`

	// The accuracy gate's cold start (gate.cold_start, design §5; contract 1.7). Written only by an instance with
	// gate.cold_start or gate.lab_bypass on; absent otherwise.
	// DataClass: the data class of the instance that recorded the outcome (synthetic | personal | production). With
	// cold start on, the gate counts only outcomes of its own class.
	DataClass string `json:"data_class,omitempty"`
	// GateBypassed: the diagnosis passed the gate by gate.lab_bypass (Diagnosis.GateTier). Never a gate sample.
	GateBypassed bool `json:"gate_bypassed,omitempty"`
	// LabelSource: where Human came from when not typed by a labeler: LabelMerge (a human merged the cold-start PR and
	// the platform verified the cause gone; or a merged one that did not resolve), LabelReject (a human closed it as a
	// wrong diagnosis / wrong fix), LabelAudit (a spot check: the platform did not fill Human, the human must choose).
	LabelSource string `json:"label_source,omitempty"`
	// MergeVerdict: what the merge alone said (correct | incorrect) — kept on audited outcomes to compare with the
	// human's answer (more than 10% disagreement voids the category's merge labels).
	MergeVerdict string `json:"merge_verdict,omitempty"`
}

// Outcome.LabelSource values.
const (
	LabelMerge  = "merge"
	LabelReject = "reject"
	LabelAudit  = "audit"
)

// Outcome.Verified checks.
const (
	VerifiedSymptom = "symptom"         // the verify query
	VerifiedTrigger = "trigger"         // the triggering alert stopped
	VerifiedCause   = "cause"           // the cause signal (VerifySpec.Cause)
	VerifiedHealth  = "workload_health" // the workload had no other symptom (verify.workload_health)
	VerifiedState   = "k8s_state"       // the fields a resync had to remove are gone from the live object
)

// Outcome.Cure values.
const (
	CureCauseRemoved = "cause_removed" // a check of the cause held (VerifiedCause)
	CureRollout      = "rollout"       // the pods were replaced by the fix; nothing checked the cause
)

// LedgerKey: the outcome's identity in the experience library — the incident, plus ".mitigation" for the
// mitigation track (an incident can have one outcome per track) and ".review" for a revert review (contract 1.8).
func (o Outcome) LedgerKey() string {
	if IsRevertReview(o.State) {
		return o.Incident + ".review"
	}
	if o.Track == TrackMitigation {
		return o.Incident + "." + TrackMitigation
	}
	return o.Incident
}

// Recorded: one recorded query result inside a case.
type Recorded struct {
	Source string   `json:"source"`
	Query  string   `json:"query"` // as executed (templated)
	Value  *float64 `json:"value,omitempty"`
	Text   string   `json:"text,omitempty"`
}

// CaseExpect: what a case should diagnose to. Rule == "" with NoMatch means: no rule may match.
type CaseExpect struct {
	Rule     string `json:"rule,omitempty"`
	NoMatch  bool   `json:"no_match,omitempty"`
	Category string `json:"category,omitempty"`
	Layer    Layer  `json:"layer,omitempty"`
}

// Case: a snapshot of a symptom and the results of every query asked about it — rules and AI
// diagnosis can be replayed offline against it (design §4.1, §4.3).
type Case struct {
	Schema   string              `json:"schema"` // case/v1
	ID       string              `json:"id"`
	Note     string              `json:"note,omitempty"`
	Symptom  Symptom             `json:"symptom"`
	Recorded map[string]Recorded `json:"recorded"`       // key: evidence name (rules) or the query string itself (AI)
	Docs     map[string]string   `json:"docs,omitempty"` // non-query context for AI (e.g. bundle excerpts), key = name
	Expect   CaseExpect          `json:"expect"`
}

// RuleEvidence: one evidence query of a rule. Query is a template: $api, $namespace, $name and
// $label_<k> are replaced from the symptom's target / labels.
type RuleEvidence struct {
	Name   string `json:"name" yaml:"name"`
	Source string `json:"source" yaml:"source"`
	Query  string `json:"query" yaml:"query"`
	Window string `json:"window,omitempty" yaml:"window,omitempty"`
}

// RuleWhen: which symptoms a rule applies to (empty = any).
type RuleWhen struct {
	Symptom    []string `json:"symptom,omitempty" yaml:"symptom,omitempty"`
	TargetKind []string `json:"target_kind,omitempty" yaml:"target_kind,omitempty"`
}

// Rule: a known pattern: symptom + evidence condition → cause + layer + fix + verify (design §4.1).
type Rule struct {
	Schema   string         `json:"schema" yaml:"schema"` // rule/v1
	ID       string         `json:"id" yaml:"id"`
	Category string         `json:"category" yaml:"category"`
	When     RuleWhen       `json:"when" yaml:"when"`
	Evidence []RuleEvidence `json:"evidence" yaml:"evidence"`
	Match    string         `json:"match" yaml:"match"` // boolean expression over evidence names
	Cause    string         `json:"cause" yaml:"cause"`
	Layer    Layer          `json:"layer" yaml:"layer"`
	Excludes []string       `json:"excludes,omitempty" yaml:"excludes,omitempty"`
	Fix      *FixSpec       `json:"fix,omitempty" yaml:"fix,omitempty"` // templated like evidence; nil for L0
	// Manual: instead of Fix, for a cause that needs a change no fixer plugin makes (a ResourceQuota, a Service
	// selector, an HPA's maxReplicas): what a human has to change, templated like evidence. The incident is
	// reported (report-only), never a PR.
	Manual string      `json:"manual,omitempty" yaml:"manual,omitempty"`
	Verify *VerifySpec `json:"verify,omitempty" yaml:"verify,omitempty"`
	// Mitigation: a fast, generic change to restore service while the cause is worked on (§6.7).
	Mitigation *RuleMitigation `json:"mitigation,omitempty" yaml:"mitigation,omitempty"`
	// Target: where the cause is (templated like evidence), when it is not the symptom's target: e.g.
	// {kind: Service, name: $label_…}. Copied into the diagnosis (Diagnosis.Target).
	Target *RuleTarget `json:"target,omitempty" yaml:"target,omitempty"`
	// Priority: when several rules match, the highest priority wins; ties are a rule-set error.
	Priority int `json:"priority,omitempty" yaml:"priority,omitempty"`
	// Knowledge: the knowledge/v1 envelope of the rule as a knowledge entry (id = the rule id, kind rule); nil = an
	// active, version 1 entry written by a human. Not evaluated.
	Knowledge *KnowledgeEnvelope `json:"knowledge,omitempty" yaml:"knowledge,omitempty"`
}

// RuleTarget: a rule's diagnosed entity (templated; namespace defaults to the symptom's).
type RuleTarget struct {
	Kind      string `json:"kind" yaml:"kind"` // Deployment | StatefulSet | Service | … or k8s-workload
	Name      string `json:"name" yaml:"name"`
	Namespace string `json:"namespace,omitempty" yaml:"namespace,omitempty"`
}

// PluginRequest / PluginResponse: the stdin/stdout protocol of fixer plugins (plugin/v1).
type PluginRequest struct {
	Schema  string   `json:"schema"`            // plugin/v1
	Op      string   `json:"op"`                // capabilities | apply
	Workdir string   `json:"workdir,omitempty"` // checked-out target repo (apply)
	Change  *FixSpec `json:"change,omitempty"`  // apply
	Target  *Target  `json:"target,omitempty"`  // apply
}

type PluginResponse struct {
	Schema       string   `json:"schema"` // plugin/v1
	OK           bool     `json:"ok"`
	Ops          []string `json:"ops,omitempty"`           // capabilities: supported change ops
	FilesChanged []string `json:"files_changed,omitempty"` // apply: relative to workdir
	Summary      string   `json:"summary,omitempty"`       // apply: one line, business language
	Error        string   `json:"error,omitempty"`
}
