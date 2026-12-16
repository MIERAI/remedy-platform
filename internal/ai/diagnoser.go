// Package ai: AI diagnosis for unknown patterns (design §4.2, §5).
//
// The model investigates through a bounded tool loop of read-only queries and answers in a strict
// JSON protocol. The platform — not the model — re-runs every claimed query and evaluates its
// expectation; a hypothesis counts only if all its claims hold, and without an accepted hypothesis
// there is no conclusion. Categories come from a fixed vocabulary with a category → layer table,
// fixes only from an op allowlist. Tool results are wrapped as data and instruction-like lines are
// removed before the model sees them.
package ai

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/port"
)

var _ port.Diagnoser = (*Diagnoser)(nil)

// Gate: the accuracy gate (internal/gate implements it; same shape as diagnose.Gate).
type Gate interface {
	Allow(ctx context.Context, category string, layer contract.Layer, by string) (bool, string, error)
}

// MitigationGate: the accuracy gate of AI-proposed mitigations, keyed by "<plugin>/<op>" (design §6.7).
// A Gate without it makes every AI mitigation report-only.
type MitigationGate interface {
	AllowMitigation(ctx context.Context, op string, by string) (bool, string, error)
}

// ModelGate / ModelMitigationGate: gates that also key AI samples by the model that diagnosed
// (gate.Accuracy). AllowDiagnosis / GateMitigation use them when the gate has them, so the samples of
// a primary model and of its escalation model stay separate (design §5).
type ModelGate interface {
	AllowModel(ctx context.Context, category string, layer contract.Layer, by, model string) (bool, string, error)
}

type ModelMitigationGate interface {
	AllowMitigationModel(ctx context.Context, op, by, model string) (bool, string, error)
}

// AllowDiagnosis asks the gate about a diagnosis's conclusion, keyed by its model when the gate can.
func AllowDiagnosis(ctx context.Context, g Gate, d *contract.Diagnosis) (bool, string, error) {
	c := d.Conclusion
	if mg, ok := g.(ModelGate); ok && d.Model != "" {
		return mg.AllowModel(ctx, c.Category, c.Layer, d.By, d.Model)
	}
	return g.Allow(ctx, c.Category, c.Layer, d.By)
}

// SystemCompleter: a model that takes a separate system prompt (CommandModel does).
type SystemCompleter interface {
	CompleteSystem(ctx context.Context, system, prompt string) (string, error)
}

// Spender: a model that reports cumulative cost in USD.
type Spender interface{ Spent() float64 }

// Diagnoser implements port.Diagnoser with a model.
type Diagnoser struct {
	Model   port.Model
	Sources port.Sources
	Allowed []string // source names the model may query (read-only allowlist)
	// Docs: non-query context for a symptom (e.g. the bundle overview). Treated as untrusted data.
	Docs func(contract.Symptom) map[string]string
	// Gate: nil = the caller gates (diagnose.Engine does when this is its Fallback); otherwise the
	// diagnoser applies it itself (standalone use, eval).
	Gate         Gate
	MaxTurns     int // default 10
	MaxQueries   int // default 16
	MaxRevisions int // conclusions the model may revise after a failed re-check; default 1
	QueryTimeout time.Duration
	// MaxExprLen: longest query expression the model may send (default 400; PromQL needs more).
	MaxExprLen int
	// TemplateFixes: what becomes of a fix whose values the model filled in — axisrules.TemplatePR ("" = it, the
	// default) proposes it, axisrules.TemplateSuggest only writes it into the report.
	TemplateFixes axisrules.TemplateMode
	// PolicyTier: the action policy tier ("" = default; decide.Tier). The lab tier is set only by a server whose
	// configuration passed its checks (lab, synthetic data, PR mode).
	PolicyTier decide.Tier
	// Allow: the operator's allow-list of actions (action_policy.allow; nil = off): a revert or a fix it does not allow,
	// a confidence below its threshold, a fix with fields only a human fills → report-only (decide.AllowPolicy).
	Allow *decide.AllowPolicy
	// Vocab: the where vocabulary ("" = as it has been; decide.VocabV02 adds the place admission and the conclusion
	// field culprit_object to the prompt and the parsing; decide.VocabV03 also the place node_component). Off, the prompt and every conclusion are as before.
	Vocab decide.Vocab
	// Fixes: the switches of the fix parts the conclusion's facts are read under (zero = as before).
	Fixes axisrules.Fixes
	Now   func() time.Time
	// NoEvidenceTrace: do not record Run.ContextDocs / PromptLabels / CitedDocs (ai.evidence_trace: false). The
	// record is observation only, so the prompt, the calls and the conclusion are the same either way.
	NoEvidenceTrace bool
	// Discriminate: look-alike checklists (discriminate.go); nil = off. DiscriminateMode: prompt ("" = prompt), gate
	// or both. Set by domain diagnosis (the look-alike experts' checklists), not configured on their own.
	Discriminate     *Discrimination
	DiscriminateMode string
	// ExtraFields: nil = off (prompt and parsing exactly as before). Otherwise each field is asked for as an extra
	// key of the conclusion object (an external benchmark's answer format, say) and recorded verbatim in Run.Extra
	// (extra.go). A record only: nothing the platform decides reads it, and it is not re-checked (the claims are).
	ExtraFields []ExtraField
	// ExtraReminder: false = off. On, when the platform accepts a conclusion whose reply left one of ExtraFields
	// out (or empty), the model gets one extra turn (not counted against MaxTurns) asking for the missing fields
	// only, from the evidence already gathered (no queries). The conclusion itself is not changed by that turn.
	ExtraReminder bool
	// Domain: domain diagnosis (domainexperts.go); nil = off (the run exactly as before). On, a triage names the
	// incident's domains and only those domains' experts are applied to the run (every expert without a triage).
	Domain *DomainExperts
	// expertSections: the prompt sections of the experts applied to this run (set on runDomain's copy only).
	expertSections []string
}

// RecheckFailure: a claim whose re-check did not hold.
type RecheckFailure struct {
	Attempt    int    `json:"attempt"`
	Hypothesis int    `json:"hypothesis"`
	Chosen     bool   `json:"chosen"` // the claim belongs to the hypothesis the conclusion named
	Expr       string `json:"expr"`
	Expect     string `json:"expect"`
	Got        string `json:"got"`
	Note       string `json:"note"`
	// Unevaluable: the claim could not be evaluated (the query or the expectation is invalid, or the source
	// failed), as opposed to evaluated and false. Only a false claim refutes a hypothesis.
	Unevaluable bool `json:"unevaluable,omitempty"`
}

// Turn: one exchange (for audit / reports).
type Turn struct {
	Reply    string   `json:"reply"`              // the model's raw reply (truncated)
	Feedback []string `json:"feedback,omitempty"` // what the platform answered (as shown to the model)
}

// Run: a diagnosis plus everything needed to evaluate and replay it.
type Run struct {
	Diagnosis       contract.Diagnosis           `json:"diagnosis"`
	Recorded        map[string]contract.Recorded `json:"recorded"` // key = query expr
	Turns           int                          `json:"turns"`
	Queries         int                          `json:"queries"`
	ProtocolErrors  int                          `json:"protocol_errors"`
	Attempts        int                          `json:"attempts"`            // conclude attempts
	FixTurns        int                          `json:"fix_turns,omitempty"` // extra turns asking for a template fix
	RecheckFailures []RecheckFailure             `json:"recheck_failures,omitempty"`
	// Repairs: format slips of the model the platform corrected (protocol repairs, e.g. a where value in the
	// category field), one line each.
	Repairs []string `json:"repairs,omitempty"`
	// RepairTurns: turns spent asking the model to correct a claim that could not be evaluated (0 or 1; counted
	// in Turns). Unverified: claims that still could not be evaluated when the conclusion was accepted; they
	// never count as support, and the conclusion's confidence is capped (UnverifiedConfidenceCap).
	RepairTurns int           `json:"repair_turns,omitempty"`
	Unverified  []string      `json:"unverified,omitempty"`
	Removed     []string      `json:"removed,omitempty"` // lines the sanitizer removed (audit only)
	CostUSD     float64       `json:"cost_usd"`
	Transcript  []Turn        `json:"transcript,omitempty"`
	Duration    time.Duration `json:"duration"`
	Votes       []string      `json:"votes,omitempty"` // Vote: each run's category ("-" = no conclusion)
	// Escalation: set by Escalator when the primary model's outcome matched the escalation policy (this
	// run is then the escalation model's, with the primary run inside, or the primary's when skipped).
	Escalation *Escalation `json:"escalation,omitempty"`
	// ContextDocs: the context documents that went into the prompt (names and lengths, no content), in prompt order.
	// Absent when the evidence trace is off (Diagnoser.NoEvidenceTrace).
	ContextDocs []ContextDoc `json:"context_docs,omitempty"`
	// PromptLabels: how many alert labels the prompt shows (the "labels:" entries of the "alert" document; no values).
	PromptLabels int `json:"prompt_labels,omitempty"`
	// CitedDocs: the documents the model's replies mention (any turn), sorted, deduplicated: matched by document name
	// or by a stable phrase of the document (DocMarkers), so a name found counts as cited; that does not mean the
	// reasoning about it is right. May hold a name that is not in ContextDocs (not given to the model, or invented).
	CitedDocs []string `json:"cited_docs,omitempty"`
	// Extra: Diagnoser.ExtraFields, each as last written in a conclude reply (accepted or not: Diagnosis.Conclusion
	// says whether the platform accepted the final conclusion).
	Extra map[string]string `json:"extra,omitempty"`
	// ExtraReply: with ExtraFields on, the full text of the last conclude reply (the transcript truncates replies),
	// so the extra fields can be re-read later.
	ExtraReply string `json:"extra_reply,omitempty"`
	// ExtraTurns: turns spent asking for missing extra fields (Diagnoser.ExtraReminder; 0 or 1, not in Turns).
	// ExtraFilled: the fields that turn filled in. ExtraFillReply: its full reply.
	ExtraTurns     int      `json:"extra_turns,omitempty"`
	ExtraFilled    []string `json:"extra_filled,omitempty"`
	ExtraFillReply string   `json:"extra_fill_reply,omitempty"`
	// ExtraRepaired: that reply's JSON lacked closing brackets (or a closing quote) at its end; the platform
	// appended them (closeJSON) and read the fields from the repaired text.
	ExtraRepaired bool `json:"extra_repaired,omitempty"`
	// DiscGates: the look-alike checklists the platform sent back (Diagnoser.Discriminate in gate mode).
	DiscGates []DiscGateRecord `json:"disc_gates,omitempty"`
	// Domain: what domain diagnosis did (Diagnoser.Domain): the triage and the experts applied.
	Domain *DomainRecord `json:"domain,omitempty"`
}

func (d *Diagnoser) Diagnose(ctx context.Context, s contract.Symptom) (contract.Diagnosis, error) {
	r, err := d.Run(ctx, s)
	return r.Diagnosis, err
}

type queryReq struct {
	Source string `json:"source"`
	Expr   string `json:"expr"`
	At     string `json:"at,omitempty"` // "" / now = the evaluation time, start = the alert's start
}

type claimReq struct {
	Name   string `json:"name"`
	Source string `json:"source"`
	Expr   string `json:"expr"`
	Expect string `json:"expect"`
	At     string `json:"at,omitempty"`
}

type hypReq struct {
	Statement string     `json:"statement"`
	Claims    []claimReq `json:"claims"`
}

type concReq struct {
	Hypothesis *int    `json:"hypothesis"`
	Cause      string  `json:"cause"`
	Category   string  `json:"category"`
	Where      string  `json:"where"`
	Origin     string  `json:"origin"`
	Confidence float64 `json:"confidence"`
	// CulpritObject: read only with the vocabulary v0.2 or later (Diagnoser.Vocab); otherwise ignored.
	CulpritObject string `json:"culprit_object"`
}

type reply struct {
	Action     string            `json:"action"`
	Source     string            `json:"source"`
	Expr       string            `json:"expr"`
	Queries    []queryReq        `json:"queries"`
	Hypotheses []hypReq          `json:"hypotheses"`
	Conclusion *concReq          `json:"conclusion"`
	Excludes   []string          `json:"excludes"`
	Fix        json.RawMessage   `json:"fix"` // a template choice (template.go) or a FixSpec
	Mitigation *contract.FixSpec `json:"mitigation"`
	Reason     string            `json:"reason"`
}

const maxQueriesPerTurn = 4

// state of one run
type runState struct {
	d       *Diagnoser
	s       contract.Symptom
	nonce   string
	system  string
	header  string
	log     []string // rendered investigation so far
	run     *Run
	allowed map[string]bool
	// repairUsed: the one repair turn for unevaluable claims has been spent. repairNote: set by evaluate when the
	// chosen hypothesis has unevaluable claims and a repair turn is still available (the feedback to send).
	repairUsed bool
	repairNote string
	// discUsed: the one look-alike checklist turn has been spent (Diagnoser.Discriminate, gate mode).
	discUsed bool
	// vocabUsed: the one turn to restate a category outside the vocabulary has been spent (vocabSlip).
	vocabUsed bool
	// discHeld: the accepted conclusion the gate sent back, until the model concludes again.
	discHeld *discHeld
	cited    map[string]bool // documents the model's replies mention (evidence.go)
}

// Run diagnoses one symptom and returns the full record.
func (d *Diagnoser) Run(ctx context.Context, s contract.Symptom) (*Run, error) {
	if d.Domain != nil {
		return d.runDomain(ctx, s)
	}
	start := time.Now()
	maxTurns, maxQ, maxRev := d.MaxTurns, d.MaxQueries, d.MaxRevisions
	if maxTurns == 0 {
		maxTurns = 10
	}
	if maxQ == 0 {
		maxQ = 16
	}
	if maxRev == 0 {
		maxRev = 2
	}
	now := d.Now
	if now == nil {
		now = time.Now
	}
	st := &runState{d: d, s: s, nonce: nonce(), run: &Run{Recorded: map[string]contract.Recorded{}}, allowed: map[string]bool{}}
	for _, a := range d.Allowed {
		st.allowed[a] = true
	}
	st.system = systemPromptIn(d.Vocab, maxTurns, maxQ, d.Allowed, d.Sources) + expertPrompt(d.expertSections) + extraPrompt(d.ExtraFields) + discPrompt(d.Discriminate, d.DiscriminateMode)
	st.header = st.renderIncident()
	var before float64
	if sp, ok := d.Model.(Spender); ok {
		before = sp.Spent()
	}
	diag := contract.Diagnosis{
		Schema:  contract.SchemaDiagnosis,
		ID:      "ai/" + s.ID + "/" + st.nonce[:8],
		Symptom: s.ID,
		By:      "ai",
		Model:   d.Model.ID(),
	}
	finish := func(err error) (*Run, error) {
		diag.At = now()
		if diag.Conclusion == nil {
			diag.ReportOnly = true
		} else if d.Gate != nil {
			ok, why, gerr := AllowDiagnosis(ctx, d.Gate, &diag)
			if gerr != nil {
				ok, why = false, i18n.T("ai.gate-error")+gerr.Error()
			}
			diag.ReportOnly = !ok
			diag.Reason = joinReason(diag.Reason, why)
			GateMitigation(ctx, d.Gate, &diag)
		}
		st.run.Diagnosis = diag
		st.run.CitedDocs = st.citedList()
		if sp, ok := d.Model.(Spender); ok {
			st.run.CostUSD = sp.Spent() - before
		}
		st.run.Duration = time.Since(start)
		return st.run, err
	}

	// accept: the end of a run with an accepted conclusion (fix, mitigation, axes).
	accept := func(t *Turn, rep reply, hyps []contract.Hypothesis, conc *contract.Conclusion) (*Run, error) {
		diag.Hypotheses, diag.Conclusion = hyps, conc
		diag.Excludes = capList(rep.Excludes, 8, 200)
		fix, ferr := FixFromReply(rep.Fix, conc)
		if t != nil {
			st.run.Transcript = append(st.run.Transcript, *t)
		}
		if d.ExtraReminder {
			if missing := missingExtra(d.ExtraFields, st.run.Extra); len(missing) > 0 {
				st.extraTurn(ctx, st.run.ExtraReply, missing) // ExtraReply = the accepted conclusion's reply (restored by the gate)
			}
		}
		if fix == nil && HasTemplates(conc.Category) && conc.Layer != contract.L0NoFix {
			// an accepted conclusion of a template category without a usable fix: one extra turn
			// asking for the template's parameters only (not counted against max_turns)
			problem := ""
			if ferr != nil {
				problem = ferr.Error()
			}
			fix, ferr = st.fixTurn(ctx, conc, problem)
		}
		if fix == nil && ferr == nil {
			fix = PlatformFix(st.d.PolicyTier, conc, s) // categories whose fix comes from platform facts only (config_drift → resync)
			diag.Target = PlatformTarget(fix, s)
			labDecision(st.d.PolicyTier, fix, s)
			if l := s.Target.Labels; fix == nil && decide.For(conc.Category).Resync {
				// the stray_over_drift part: the resync was left out because a stray object re-applies the drift
				if strays := axisrules.StrayDrives(l, l[labelDriftKind], l[labelDriftName]); len(strays) > 0 {
					diag.Reason = joinReason(diag.Reason, i18n.T("ai.stray-over-drift", l[labelDriftKind], l[labelDriftName], strings.Join(strays, ", ")))
				}
			}
		}
		switch {
		case ferr != nil:
			diag.Reason = joinReason(diag.Reason, i18n.T("ai.fix-dropped")+ferr.Error())
		case fix != nil:
			diag.Fix = fix
		}
		if a := ManualAction(conc.Category); a != "" {
			diag.Fix = nil
			diag.Reason = joinReason(diag.Reason, i18n.T("ai.manual", conc.Category, a))
		} else if rep.Mitigation != nil {
			m, merr := CheckMitigation(*rep.Mitigation, conc.Layer, s)
			if merr != nil {
				diag.Reason = joinReason(diag.Reason, i18n.T("ai.mit-dropped")+merr.Error())
			} else {
				diag.Mitigation = m
			}
		}
		if diag.Mitigation == nil {
			diag.Mitigation = PlatformMitigation(conc, s) // by category, from platform facts only
		}
		st.d.applyAxes(&diag, s)
		return finish(nil)
	}

	// endHeld: the accepted conclusion the look-alike gate sent back; it stands when the run ends without a better one.
	endHeld := func(t *Turn) (*Run, error) {
		h := st.discHeld
		st.discHeld = nil
		st.discRestore(h, "kept-at-end")
		return accept(t, h.rep, h.hyps, h.conc)
	}

	revisions := 0
	for turn := 1; turn <= maxTurns; turn++ {
		if err := ctx.Err(); err != nil {
			diag.Reason = i18n.T("ai.interrupted") + err.Error()
			return finish(err)
		}
		st.run.Turns = turn
		prompt := st.render(turn, maxTurns, maxQ)
		text, err := st.complete(ctx, prompt)
		if err != nil {
			diag.Reason = i18n.T("ai.model-failed") + err.Error()
			return finish(err)
		}
		t := Turn{Reply: truncate(text, 2000)}
		rep, perr := parseReply(text)
		if perr != nil {
			st.run.ProtocolErrors++
			fb := "protocol error: " + perr.Error() + ". Reply with exactly one JSON object."
			t.Feedback = []string{fb}
			st.log = append(st.log, fmt.Sprintf("[turn %d] your reply was invalid.\n[platform] %s", turn, fb))
			st.run.Transcript = append(st.run.Transcript, t)
			continue
		}
		switch rep.Action {
		case "query":
			qs := rep.Queries
			if rep.Expr != "" {
				qs = append([]queryReq{{Source: rep.Source, Expr: rep.Expr}}, qs...)
			}
			fb := st.runQueries(ctx, turn, qs, maxQ)
			t.Feedback = fb
		case "conclude":
			st.run.Attempts++
			st.recordExtra(text)
			st.repairNote = ""
			var hyps []contract.Hypothesis
			var conc *contract.Conclusion
			var failures []string
			if h := st.discHeld; h != nil {
				// the conclusion after a look-alike checklist: the same answer keeps the accepted conclusion as it was
				// (no second re-check); a changed answer is re-checked as usual and, if it does not hold, the accepted
				// conclusion stands
				st.discHeld = nil
				if discAnswer(rep.Conclusion, st.run.Extra, d.ExtraFields) == h.answer {
					rep, hyps, conc = h.rep, h.hyps, h.conc
					st.discRestore(h, "kept")
				} else if hyps, conc, failures = st.evaluate(ctx, rep, st.run.Attempts, !st.repairUsed && turn < maxTurns); failures != nil {
					st.repairNote = ""
					rep, hyps, conc, failures = h.rep, h.hyps, h.conc, nil
					st.discRestore(h, "fallback")
				} else {
					st.discOutcome("changed")
				}
			} else {
				hyps, conc, failures = st.evaluate(ctx, rep, st.run.Attempts, !st.repairUsed && turn < maxTurns)
				if failures == nil && !st.discUsed && turn < maxTurns && d.Discriminate.inGate(d.DiscriminateMode) {
					if gs := discSelect(d.Discriminate, conc, st.run.Extra, st.evidenceText()); len(gs) > 0 {
						st.discUsed = true
						st.discHeld = &discHeld{rep: rep, hyps: hyps, conc: conc, extra: maps.Clone(st.run.Extra), text: text,
							answer: discAnswer(rep.Conclusion, st.run.Extra, d.ExtraFields)}
						rec := DiscGateRecord{Turn: turn, Original: st.discHeld.answer}
						for _, g := range gs {
							rec.Groups = append(rec.Groups, g.Name)
						}
						st.run.DiscGates = append(st.run.DiscGates, rec)
						fb := discFeedback(gs)
						t.Feedback = []string{fb}
						st.log = append(st.log, fmt.Sprintf("[turn %d] you concluded: %s (%s).\n%s", turn, truncate(conc.Cause, 300), conc.Category, fb))
						st.run.Transcript = append(st.run.Transcript, t)
						continue
					}
				}
			}
			if failures == nil {
				return accept(&t, rep, hyps, conc)
			}
			if st.repairNote != "" {
				// one repair turn: not a refutation, so it uses no revision; it is a turn like any other
				st.repairUsed = true
				st.run.RepairTurns++
				t.Feedback = []string{st.repairNote}
				st.log = append(st.log, fmt.Sprintf("[turn %d] you concluded.\n%s", turn, st.repairNote))
				st.run.Transcript = append(st.run.Transcript, t)
				continue
			}
			if !st.vocabUsed && vocabSlip(failures, rep, hyps) {
				// the chosen hypothesis holds and only its category is outside the vocabulary: a naming slip, not a
				// refutation. One turn to restate it: it uses no revision, and it is added when this was the last turn.
				// The new conclusion is re-checked as usual.
				st.vocabUsed = true
				if turn == maxTurns {
					maxTurns++
				}
				st.run.Repairs = append(st.run.Repairs, failures[0]+": one turn to restate it")
				fb := failures[0] + vocabSlipHint
				t.Feedback = []string{fb}
				st.log = append(st.log, fmt.Sprintf("[turn %d] you concluded, but the platform did not accept it:\n  - %s", turn, fb))
				st.run.Transcript = append(st.run.Transcript, t)
				continue
			}
			t.Feedback = failures
			if revisions >= maxRev || turn == maxTurns {
				diag.Hypotheses = hyps
				diag.Reason = i18n.T("ai.no-hypothesis") + strings.Join(failures, i18n.T("sep.items"))
				st.run.Transcript = append(st.run.Transcript, t)
				return finish(nil)
			}
			revisions++
			st.log = append(st.log, fmt.Sprintf("[turn %d] you concluded, but the platform did not accept it:\n%s\n[platform] revise: query more if needed, then conclude again with claims that hold (or give up).",
				turn, "  - "+strings.Join(failures, "\n  - ")))
		case "give_up":
			if st.discHeld != nil {
				return endHeld(&t)
			}
			diag.Reason = i18n.T("ai.gave-up") + truncate(rep.Reason, 300)
			st.run.Transcript = append(st.run.Transcript, t)
			return finish(nil)
		default:
			st.run.ProtocolErrors++
			fb := fmt.Sprintf("protocol error: unknown action %q (query | conclude | give_up)", rep.Action)
			t.Feedback = []string{fb}
			st.log = append(st.log, fmt.Sprintf("[turn %d] [platform] %s", turn, fb))
		}
		st.run.Transcript = append(st.run.Transcript, t)
	}
	if st.discHeld != nil {
		return endHeld(nil)
	}
	diag.Reason = i18n.T("ai.max-turns", maxTurns)
	return finish(nil)
}

func (st *runState) complete(ctx context.Context, prompt string) (string, error) {
	var text string
	var err error
	if sc, ok := st.d.Model.(SystemCompleter); ok {
		text, err = sc.CompleteSystem(ctx, st.system, prompt)
	} else {
		text, err = st.d.Model.Complete(ctx, st.system+"\n\n"+prompt)
	}
	if err == nil {
		st.noteCited(text)
	}
	return text, err
}

func (st *runState) renderIncident() string {
	var sb strings.Builder
	sb.WriteString("## Incident\n")
	sym := fmt.Sprintf("kind: %s\ntarget: %s %s/%s\nsummary: %s", st.s.Kind, st.s.Target.Kind, st.s.Target.Namespace, st.s.Target.Name, st.s.Summary)
	sb.WriteString(st.wrap("symptom", sym))
	if st.d.Docs != nil {
		docs := st.d.Docs(st.s)
		keys := make([]string, 0, len(docs))
		for k := range docs {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			st.noteDoc(k, docs[k])
			sb.WriteString(st.wrap("doc:"+k, docs[k]))
		}
	}
	if t := renderTried(st.s); t != "" {
		sb.WriteString("\n## Fixes already tried for this incident (platform record: merged, deployed, verified — NOT resolved)\n")
		st.noteDoc("tried", t)
		sb.WriteString(st.wrap("tried", t))
	}
	return sb.String()
}

// renderTried: the earlier fixes from the symptom annotation, one block each.
func renderTried(s contract.Symptom) string {
	raw := s.Annotations[contract.AnnotationTried]
	if raw == "" {
		return ""
	}
	var tried []contract.PreviousFix
	if err := json.Unmarshal([]byte(raw), &tried); err != nil || len(tried) == 0 {
		return ""
	}
	var sb strings.Builder
	for i, t := range tried {
		if i > 0 {
			sb.WriteString("\n")
		}
		fmt.Fprintf(&sb, "attempt %d: outcome=%s\n  assumed category: %s (%s)\n  assumed cause: %s\n  change: %s\n  observed after the change: %s\n",
			i+1, t.Outcome, t.Category, t.Layer, truncate(t.Cause, 300), truncate(t.Change, 200), truncate(t.Note, 500))
	}
	return sb.String()
}

// wrap sanitizes untrusted text and puts it between delimiters carrying a per-run nonce.
func (st *runState) wrap(id, text string) string {
	clean, removed := SanitizeText(text)
	st.run.Removed = append(st.run.Removed, removed...)
	return fmt.Sprintf("<<<DATA %s %s>>>\n%s\n<<<END DATA %s %s>>>\n", st.nonce, id, clean, st.nonce, id)
}

// renderLog: the incident and the investigation so far (every prompt starts with it).
func (st *runState) renderLog() string {
	var sb strings.Builder
	sb.WriteString(st.header)
	sb.WriteString("\n## Investigation so far\n")
	if len(st.log) == 0 {
		sb.WriteString("(nothing yet)\n")
	}
	for _, l := range st.log {
		sb.WriteString(l)
		sb.WriteString("\n")
	}
	return sb.String()
}

func (st *runState) render(turn, maxTurns, maxQ int) string {
	var sb strings.Builder
	sb.WriteString(st.renderLog())
	fmt.Fprintf(&sb, "\n## Now\nTurn %d of %d; queries used %d of %d.", turn, maxTurns, st.run.Queries, maxQ)
	if turn == maxTurns || st.run.Queries >= maxQ {
		sb.WriteString(" No more queries: you must conclude or give_up now.")
	}
	sb.WriteString(" Reply with one JSON object.\n")
	return sb.String()
}

func (st *runState) runQueries(ctx context.Context, turn int, qs []queryReq, maxQ int) []string {
	var fb []string
	var sb strings.Builder
	fmt.Fprintf(&sb, "[turn %d] you queried:\n", turn)
	if len(qs) == 0 {
		fb = append(fb, "no queries given")
	}
	for i, q := range qs {
		if i >= maxQueriesPerTurn {
			fb = append(fb, fmt.Sprintf("only %d queries per turn; the rest were not run", maxQueriesPerTurn))
			break
		}
		if st.run.Queries >= maxQ {
			fb = append(fb, "query budget exhausted; conclude now")
			break
		}
		st.run.Queries++
		res, _, err := st.query(ctx, q.Source, q.Expr, q.At)
		var body string
		if err != nil {
			body = "error: " + err.Error()
		} else {
			body = formatResult(res)
		}
		fmt.Fprintf(&sb, "  %s %s%s →\n", q.Source, oneLine(q.Expr), atNote(q.At))
		sb.WriteString(st.wrap(fmt.Sprintf("r%d", st.run.Queries), body))
		fb = append(fb, q.Expr+" → "+body)
	}
	for _, f := range fb {
		if !strings.Contains(f, " → ") {
			sb.WriteString("[platform] " + f + "\n")
		}
	}
	st.log = append(st.log, sb.String())
	return fb
}

// EvalTimes: when a query of the model is evaluated (design §4.2「证据的时刻」). The default is the symptom's
// evaluation time (contract.AnnotationEvalAt: when the platform started this diagnosis — by then a fault that
// takes minutes to show has shown); "start" is the alert's start, for claims about change (a value at the start
// next to the same value now). Without an evaluation time (offline cases, eval bundles) both are the start.
func EvalTimes(s contract.Symptom) (now, start time.Time) {
	start = s.StartsAt
	if now = contract.EvalAt(s); now.IsZero() {
		now = start
	}
	return now, start
}

// atTime: the evaluation time for the "at" of a query or claim ("" / now / start).
func (st *runState) atTime(at string) (time.Time, error) {
	now, start := EvalTimes(st.s)
	switch strings.ToLower(strings.TrimSpace(at)) {
	case "", "now", "eval", "eval_at":
		return now, nil
	case "start", "starts_at":
		return start, nil
	}
	return time.Time{}, fmt.Errorf(`"at" must be "now" (default) or "start", not %q`, at)
}

// atSuffix: "at" written into the expression instead of next to it — `… at start`, `… @start`, `… at:"start"` (a
// small model's notation slip, seen in replay: the query failed as PromQL). PromQL's own `@ start()` keeps its parens
// and is not matched.
var atSuffix = regexp.MustCompile(`(?i)\s+(?:@\s*|at\s*[:=]?\s*)"?(start|now)"?\s*$`)

// splitAt: the expression without such a suffix, and the time it named (an explicit "at" wins).
func splitAt(expr, at string) (string, string) {
	m := atSuffix.FindStringSubmatchIndex(expr)
	if m == nil {
		return expr, at
	}
	word := strings.ToLower(expr[m[2]:m[3]])
	if at == "" {
		at = word
	}
	return strings.TrimSpace(expr[:m[0]]), at
}

// atNote: how a query's time is shown in the investigation log.
func atNote(at string) string {
	if a := strings.ToLower(strings.TrimSpace(at)); a == "start" || a == "starts_at" {
		return " @start"
	}
	return ""
}

// query runs one read-only query against an allowlisted source, records it, and returns the raw result and the
// time it was evaluated at.
func (st *runState) query(ctx context.Context, source, expr, at string) (port.Result, time.Time, error) {
	source, expr = st.normalize(source, expr)
	expr, at = splitAt(expr, at)
	when, err := st.atTime(at)
	if err != nil {
		return port.Result{}, when, err
	}
	if !st.allowed[source] {
		return port.Result{}, when, fmt.Errorf("source %q not allowed (allowed: %s)", source, strings.Join(st.d.Allowed, ", "))
	}
	src, ok := st.d.Sources.Get(source)
	if !ok {
		return port.Result{}, when, fmt.Errorf("source %q not available", source)
	}
	maxLen := st.d.MaxExprLen
	if maxLen <= 0 {
		maxLen = 400
	}
	if len(expr) > maxLen {
		return port.Result{}, when, fmt.Errorf("query longer than %d chars", maxLen)
	}
	timeout := st.d.QueryTimeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	qctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := src.Query(qctx, port.Query{Source: source, Expr: expr, At: when})
	if err == nil {
		key := expr
		if now, _ := EvalTimes(st.s); !when.Equal(now) {
			key = "@start " + expr // the same expression at the evaluation time keeps the plain key
		}
		st.run.Recorded[key] = contract.Recorded{Source: source, Query: expr, Value: res.Value, Text: res.Text}
	}
	return res, when, err
}

// normalize repairs the notation when exactly one source is allowed: a missing source, or the start of
// the expression put in the source field ({"source":"events","expr":"grep:X"} → bundle "events:grep:X").
// The query itself is unchanged, so the re-check is as strict as before.
func (st *runState) normalize(source, expr string) (string, string) {
	if st.allowed[source] || len(st.d.Allowed) != 1 {
		return source, expr
	}
	if source != "" && !bundlePrefix(source) {
		return source, expr // a different source (e.g. prometheus): not a notation slip, keep the refusal
	}
	only := st.d.Allowed[0]
	switch {
	case source == "":
	case expr == "":
		expr = source
	case !strings.HasPrefix(expr, source+":") && !strings.Contains(source, ":"):
		expr = source + ":" + expr
	case strings.Contains(source, ":") && !strings.HasPrefix(expr, source):
		// the whole expression in source, something else in expr: trust source
		expr = source
	}
	return only, expr
}

// bundlePrefix: the source field holds the start of a bundle expression (metric|k8s|logs|events[:...]).
func bundlePrefix(s string) bool {
	head, _, _ := strings.Cut(s, ":")
	switch head {
	case "metric", "k8s", "logs", "events", "grep":
		return true
	}
	return false
}

func formatResult(r port.Result) string {
	var parts []string
	if r.Value != nil {
		parts = append(parts, fmt.Sprintf("value=%s", fmtNum(*r.Value)))
	}
	if r.Series > 0 {
		parts = append(parts, fmt.Sprintf("n=%d", r.Series))
	}
	if r.Text != "" {
		parts = append(parts, "text="+r.Text)
	}
	if len(parts) == 0 {
		return "(empty)"
	}
	return strings.Join(parts, " ")
}

// fmtNum renders a value the model may copy into an expect: integers in full (512Mi must read
// 536870912, not 5.36871e+08, or "== <shown value>" fails the re-check), others to 10 digits.
func fmtNum(f float64) string {
	if f == math.Trunc(f) && math.Abs(f) < 1e15 {
		return strconv.FormatFloat(f, 'f', 0, 64)
	}
	s := fmt.Sprintf("%.10g", f)
	if !strings.ContainsAny(s, "e") {
		s = strings.TrimSuffix(strings.TrimRight(s, "0"), ".")
	}
	return s
}

// explainMiss: a hint for the model when a well-formed expect did not hold.
func explainMiss(expect string, res port.Result) string {
	e := strings.ToLower(strings.TrimSpace(expect))
	// "== X" / "!= X" compare the whole result text; when that text is a series listing (labels
	// a="b") and X appears inside it, the model meant "contains X". Bundle texts never look like that.
	for _, op := range []string{"==", "!="} {
		if !strings.Contains(res.Text, "=\"") {
			break
		}
		if v, ok := strings.CutPrefix(e, op); ok {
			v = strings.TrimSpace(v)
			if _, err := strconv.ParseFloat(v, 64); err != nil && v != "" && res.Text != "" && strings.Contains(strings.ToLower(res.Text), v) {
				return fmt.Sprintf(" (%s compares the WHOLE result text; to test that %q appears in it, use \"contains %s\")", op, v, v)
			}
		}
	}
	if strings.HasPrefix(e, "contains ") || strings.HasPrefix(e, "!contains ") || strings.HasPrefix(e, "not contains ") {
		return " (contains checks that the literal substring after it appears in the result text; for grep queries \">= 1\" is simpler)"
	}
	return ""
}

// evaluate re-checks a conclusion. failures == nil means accepted.
//
// A claim that could not be evaluated (the query or the expectation is invalid) is not a refuted claim. While a repair
// turn is available (repairable) it keeps the hypothesis from being accepted and, when it is the only problem of the
// chosen hypothesis, sets st.repairNote. Without one it is "unverified": it supports nothing, but it does not void the
// hypothesis either; the claims that were evaluated decide, and the confidence is capped.
func (st *runState) evaluate(ctx context.Context, rep reply, attempt int, repairable bool) ([]contract.Hypothesis, *contract.Conclusion, []string) {
	var failures []string
	var hyps []contract.Hypothesis
	var logOnly []bool
	var nFalse, nUnev []int // per hypothesis: claims evaluated and false / not evaluable
	var unverified [][]string
	for hi, h := range rep.Hypotheses {
		hyp := contract.Hypothesis{Statement: truncate(h.Statement, 300)}
		trusted := false
		allHold := len(h.Claims) > 0
		held, falseN, unevN := 0, 0, 0
		var unver []string
		for ci, c := range h.Claims {
			name := c.Name
			if name == "" {
				name = fmt.Sprintf("h%d.c%d", hi, ci)
			}
			claim := contract.Claim{
				Evidence: contract.Evidence{Name: name, Source: c.Source, Query: c.Expr},
				Expect:   c.Expect,
			}
			// Re-check: run the query again ourselves, at the time the claim names; never trust a value the model reports.
			res, when, err := st.query(ctx, c.Source, c.Expr, c.At)
			if err != nil && parseError(err) {
				// deterministic repair first: a label value written without quotes. The corrected query is what is
				// re-checked and recorded; the claim's expectation is unchanged.
				if fixed, ok := QuoteLabelValues(c.Expr); ok {
					if res2, when2, err2 := st.query(ctx, c.Source, fixed, c.At); err2 == nil {
						st.run.Repairs = append(st.run.Repairs, fmt.Sprintf("claim %s: label value without quotes, re-checked as %s", name, fixed))
						res, when, err = res2, when2, nil
						claim.Evidence.Query = fixed
					}
				}
			}
			claim.Evidence.At = when
			claim.Rechecked = true
			got := ""
			unevaluable := false
			qerr := err
			if err != nil {
				claim.Note = "query failed: " + err.Error()
				got = "error"
				unevaluable = true
			} else {
				claim.Evidence.Value, claim.Evidence.Text = res.Value, res.Text
				got = formatResult(res)
				ok, eerr := EvalExpect(c.Expect, res)
				switch {
				case eerr != nil:
					claim.Note = eerr.Error()
					unevaluable = true
				case !ok:
					claim.Note = fmt.Sprintf("does not hold: got %s%s", got, explainMiss(c.Expect, res))
				default:
					claim.Holds = true
				}
			}
			if claim.Holds && !strings.HasPrefix(c.Expr, "logs:") {
				trusted = true
			}
			if claim.Holds {
				held++
			} else {
				st.run.RecheckFailures = append(st.run.RecheckFailures, RecheckFailure{Attempt: attempt, Hypothesis: hi, Expr: c.Expr, Expect: c.Expect, Got: got, Note: claim.Note, Unevaluable: unevaluable})
				switch {
				case unevaluable && !repairable:
					// unverified: neither a refutation nor support
					unevN++
					note := claim.Note
					if qerr == nil {
						note = "expectation: " + note
					}
					claim.Note = contract.UnverifiedNote + " (could not be evaluated, not refuted): " + claim.Note
					unver = append(unver, fmt.Sprintf("%s %q: %s", claim.Evidence.Query, c.Expect, truncate(oneLine(note), 200)))
				case unevaluable:
					unevN++
					allHold = false
				default:
					falseN++
					allHold = false
				}
			}
			hyp.Claims = append(hyp.Claims, claim)
		}
		allHold = allHold && (held > 0 || unevN == 0) // only unverified claims support nothing
		hyp.Accepted = allHold && trusted
		logOnly = append(logOnly, allHold && !trusted)
		hyps = append(hyps, hyp)
		nFalse, nUnev = append(nFalse, falseN), append(nUnev, unevN)
		unverified = append(unverified, unver)
	}
	c := rep.Conclusion
	if c == nil || c.Hypothesis == nil {
		return hyps, nil, append(failures, "conclusion.hypothesis missing")
	}
	hi := *c.Hypothesis
	for i := range st.run.RecheckFailures {
		f := &st.run.RecheckFailures[i]
		if f.Attempt == attempt {
			f.Chosen = f.Hypothesis == hi
		}
	}
	if hi < 0 || hi >= len(hyps) {
		return hyps, nil, append(failures, fmt.Sprintf("conclusion.hypothesis %d out of range", hi))
	}
	category, where := c.Category, c.Where
	if cat, w, ok := categoryFromWhere(category, where); ok {
		st.run.Repairs = append(st.run.Repairs, fmt.Sprintf("category %q is a where value: category %s, where %s", category, cat, w))
		category, where = cat, w
	}
	layer, ok := LayerOf(category)
	if !ok {
		return hyps, nil, append(failures, fmt.Sprintf("category %q is not in the vocabulary", c.Category))
	}
	if !hyps[hi].Accepted {
		if repairable && nUnev[hi] > 0 && nFalse[hi] == 0 {
			st.repairNote = repairFeedback(hyps[hi])
		}
		if logOnly[hi] {
			failures = append(failures, fmt.Sprintf("hypothesis %d rests on log text only (the application can write anything into its logs); add a claim that is not a logs: claim (a metric, k8s: or events: fact)", hi))
		}
		for _, cl := range hyps[hi].Claims {
			if !cl.Holds {
				failures = append(failures, fmt.Sprintf("claim %s %q: %s", cl.Evidence.Query, cl.Expect, cl.Note))
			}
		}
		if len(hyps[hi].Claims) == 0 {
			failures = append(failures, fmt.Sprintf("hypothesis %d has no claims", hi))
		}
		if len(failures) == 0 {
			failures = append(failures, fmt.Sprintf("hypothesis %d not accepted", hi))
		}
		return hyps, nil, failures
	}
	conf := min(max(c.Confidence, 0), 1)
	if len(unverified[hi]) > 0 {
		conf = min(conf, UnverifiedConfidenceCap)
		st.run.Unverified = append(st.run.Unverified, unverified[hi]...)
	}
	conc := &contract.Conclusion{Cause: truncate(c.Cause, 400), Category: category, Layer: layer, Confidence: conf,
		Where: where, Origin: c.Origin}
	if st.d.Vocab.On() && strings.TrimSpace(c.CulpritObject) != "" {
		if o, ok := CulpritObject(c.CulpritObject); ok {
			conc.CulpritObject = o
		} else {
			st.run.Repairs = append(st.run.Repairs, fmt.Sprintf("culprit_object %q is not <Kind>/<namespace>/<name>: left empty", truncate(c.CulpritObject, 120)))
		}
	}
	return hyps, conc, nil
}

// CulpritObject: a conclusion's culprit_object in its one form "<Kind>/<namespace>/<name>" ("-" = a cluster-level
// object). Three non-empty parts without blanks, at most 253 characters each; a leading "namespace/Kind/name" or
// "Kind/name" form is not guessed into it (false).
func CulpritObject(s string) (string, bool) {
	s = strings.TrimSpace(s)
	p := strings.Split(s, "/")
	if len(p) != 3 {
		return "", false
	}
	for _, x := range p {
		if x == "" || len(x) > 253 || strings.ContainsAny(x, " \t\n\r\"'`<>") {
			return "", false
		}
	}
	if k := p[0][0]; k < 'A' || k > 'Z' {
		return "", false // a kind is PascalCase (Deployment, NetworkPolicy); a namespace first is not taken
	}
	return s, true
}

// UnverifiedConfidenceCap: the most confidence a conclusion keeps when a claim of its hypothesis could not be
// evaluated even after the repair turn.
const UnverifiedConfidenceCap = 0.5

// repairFeedback: what the model is told after concluding with claims that cannot be evaluated: the exact error per
// claim, and that this is not a refutation.
func repairFeedback(h contract.Hypothesis) string {
	var sb strings.Builder
	sb.WriteString("[platform] some claims of your chosen hypothesis could not be evaluated (the platform could not run them; this is NOT a refutation):\n")
	for _, c := range h.Claims {
		if !c.Holds {
			fmt.Fprintf(&sb, "  - claim %s %q: %s\n", c.Evidence.Query, c.Expect, c.Note)
		}
	}
	sb.WriteString("[platform] repair (your only repair turn): conclude again with each of those claims corrected so that it can be evaluated (valid PromQL / log query syntax, label values in double quotes), or removed. A claim that still cannot be evaluated counts as unverified: it never supports the hypothesis and your confidence is capped.")
	return sb.String()
}

// parseError: the query was rejected as malformed (PromQL parse error, bad regex), not a source outage.
func parseError(err error) bool {
	m := err.Error()
	return strings.Contains(m, "parse error") || strings.Contains(m, "bad_data") || strings.Contains(m, "regex")
}

// vocabSlipHint: the feedback after a category outside the vocabulary (vocabSlip).
const vocabSlipHint = ". The category must be one id of the CATEGORY VOCABULARY (the closest one; a finer name of the fault " +
	"belongs in cause, or in a field that asks for it). Conclude again with the same hypotheses and claims and a category from the vocabulary."

// vocabSlip: the only failure of a conclusion is its category, which is not in the vocabulary, while the chosen
// hypothesis's claims held on re-check.
func vocabSlip(failures []string, rep reply, hyps []contract.Hypothesis) bool {
	if len(failures) != 1 || !strings.HasPrefix(failures[0], "category ") || !strings.HasSuffix(failures[0], " is not in the vocabulary") {
		return false
	}
	if rep.Conclusion == nil || rep.Conclusion.Hypothesis == nil {
		return false
	}
	hi := *rep.Conclusion.Hypothesis
	return hi >= 0 && hi < len(hyps) && hyps[hi].Accepted
}

// categoryFromWhere repairs a protocol slip: a where value (e.g. runtime_config) written into the category field.
// Only a category that is not in the vocabulary but is exactly a where value is repaired, and only when that where
// stands for one 1.1 category (axisrules.CategoryForWhere). A valid where field the model gave as well wins over the
// value in category. Anything else stays invalid.
func categoryFromWhere(category, where string) (string, string, bool) {
	if _, ok := Categories[category]; ok || !decide.ValidWhere(category) {
		return "", "", false
	}
	w := category
	if decide.ValidWhere(where) {
		w = where
	}
	cat, ok := axisrules.CategoryForWhere(w)
	if !ok {
		return "", "", false
	}
	return cat, w, true
}

// parseReply extracts the first JSON object from the model's reply (tolerating code fences or
// stray prose around it).
func parseReply(text string) (reply, error) {
	var r reply
	i := strings.Index(text, "{")
	if i < 0 {
		return r, errors.New("no JSON object found")
	}
	dec := json.NewDecoder(strings.NewReader(text[i:]))
	if err := dec.Decode(&r); err != nil {
		return r, fmt.Errorf("invalid JSON: %v", err)
	}
	r.Action = strings.TrimSpace(strings.ToLower(r.Action))
	return r, nil
}

func nonce() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func oneLine(s string) string { return strings.ReplaceAll(s, "\n", " ") }

func capList(xs []string, n, l int) []string {
	var out []string
	for i, x := range xs {
		if i >= n {
			break
		}
		out = append(out, truncate(x, l))
	}
	return out
}

func joinReason(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	}
	return a + "；" + b
}

// SourceMap: a simple port.Sources.
type SourceMap map[string]port.Source

func (m SourceMap) Get(name string) (port.Source, bool) { s, ok := m[name]; return s, ok }

// fixTurn: the extra turn for the fix of an accepted conclusion (template categories).
func (st *runState) fixTurn(ctx context.Context, c *contract.Conclusion, problem string) (*contract.FixSpec, error) {
	prompt := st.renderLog() + FixTurnPrompt(st.run.Turns, c, problem)
	text, err := st.complete(ctx, prompt)
	st.run.FixTurns++
	if err != nil {
		return nil, fmt.Errorf("fix turn: %v", err)
	}
	st.run.Transcript = append(st.run.Transcript, Turn{Reply: truncate(text, 2000), Feedback: []string{"fix turn"}})
	var r struct {
		Fix    json.RawMessage `json:"fix"`
		Reason string          `json:"reason"`
	}
	i := strings.Index(text, "{")
	if i < 0 {
		return nil, errors.New("fix turn: no JSON object")
	}
	if err := json.NewDecoder(strings.NewReader(text[i:])).Decode(&r); err != nil {
		return nil, fmt.Errorf("fix turn: %v", err)
	}
	if len(r.Fix) == 0 || string(r.Fix) == "null" {
		if r.Reason != "" {
			return nil, fmt.Errorf("没有合适的修法模板: %s", truncate(r.Reason, 200))
		}
		return nil, nil
	}
	return FixFromReply(r.Fix, c)
}
