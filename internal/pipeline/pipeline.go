// Package pipeline: the kernel's scheduling of the diagnosis stages (architecture v2 §3 item 1, §4, step A1). A stage
// is one way of diagnosing — the rules, a model-free method (differential trees, peer diff, dependency localization),
// the model — behind one interface: it concludes or it abstains. The kernel runs the configured stages in order, each
// under supervision (internal/supervise) and traced; the first that concludes ends the chain, an abstention hands the
// symptom to the next. Under the conservative arbitration (step A2) the stages after the first conclusion still run and
// a conclusion that differs from the first makes the outcome a conflict. What a stage does is its own package's
// business; how stages are chained and arbitrated is decided here only.
package pipeline

import (
	"context"
	"errors"
	"fmt"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/supervise"
	"github.com/MIERAI/remedy-platform/internal/trace"
)

// Stage: one diagnosis stage.
type Stage interface {
	// Name: the stage's name in the configuration (pipeline.diagnose) and in the trace.
	Name() string
	// Run: a conclusion, or an abstention. An error ends the whole diagnosis (it is retried; e.g. a failed source
	// query: a rule never silently "does not match" because a query failed); it is not an abstention.
	Run(ctx context.Context, in Input) (Result, error)
}

// Input: what a stage sees: the symptom (its evidence is in its labels and annotations, set by the context providers)
// and what the stages before it said.
type Input struct {
	Symptom contract.Symptom
	Prior   []Step
}

// Result: a stage's answer. Diagnosis nil = the stage abstains; otherwise it concludes and the chain ends — even when
// the diagnosis itself has no conclusion (the model's "nothing verifiable": the stage has answered, and today nothing
// after it runs). Confidence: how sure the stage is, 0..1 (0 = not stated); read by the arbitration of step A2, not by
// the chain. Reasons: why it abstained (they end up in a "no conclusion" diagnosis) or concluded.
type Result struct {
	Diagnosis  *contract.Diagnosis
	Confidence float64
	Reasons    []string
	Shadow     []contract.Shadow // what shadow entries of the stage would have concluded (concluding or not)
}

// Concludes: the stage concluded.
func (r Result) Concludes() bool { return r.Diagnosis != nil }

// Abstain: an abstention with its reasons.
func Abstain(reasons ...string) Result { return Result{Reasons: reasons} }

// Conclude: a conclusion; the confidence is the conclusion's own (0 when it states none).
func Conclude(d contract.Diagnosis) Result {
	r := Result{Diagnosis: &d}
	if d.Conclusion != nil {
		r.Confidence = d.Conclusion.Confidence
	}
	return r
}

// Policy: how the kernel supervises a stage. A stage states it by implementing Supervised; without it: kind stage,
// its own name, the pass's context, a fault abstains silently, errors as they are.
type Policy struct {
	// Kind: the supervision kind (its timeout, its fault counter).
	Kind supervise.Kind
	// Name: the name of the supervised call ("" = the stage's name).
	Name string
	// Detached: the pass's cancellation does not end the stage, only its bound does (in-memory stages: they finish).
	Detached bool
	// FaultEnds: a crash or timeout of the stage ends the diagnosis with the fault as its error instead of an
	// abstention (the rule stage: as a source fault does).
	FaultEnds bool
	// FaultReasons: the reasons of the abstention a fault becomes (nil = none).
	FaultReasons func(*supervise.Fault) []string
	// Err: the error the diagnosis ends with when the stage fails (nil = the error as it is).
	Err func(error) error
	// Gated: the stage's conclusions pass through the accuracy gate (the engine's; every model conclusion does).
	Gated bool
	// Final: the stage's conclusion ends the chain under every arbitration (the rules: no later stage overrides them).
	Final bool
}

// Supervised: a stage that states its supervision policy.
type Supervised interface {
	Supervision() Policy
}

// PolicyOf: s's policy.
func PolicyOf(s Stage) Policy {
	p := Policy{Kind: supervise.Stage}
	if sv, ok := s.(Supervised); ok {
		p = sv.Supervision()
	}
	if p.Name == "" {
		p.Name = s.Name()
	}
	return p
}

// Step outcomes.
const (
	Concluded = "concluded"
	Abstained = "abstained"
	Faulted   = "fault"
	Failed    = "error"
	// conservative: a later conclusion against the first (Compare); a model not run; the arbitration step and outcomes
	Agrees      = "agrees"
	Conflicts   = "conflicts"
	Skipped     = "skipped"
	Arbitration = "arbitration"
	Agreed      = "agreed"
	Conflict    = "conflict"
	Single      = "single"
)

// Mode: how the conclusions of the stages are arbitrated.
type Mode string

const (
	// First: the first conclusion ends the chain (the default; as before step A2).
	First Mode = "first"
	// Conservative: after the first conclusion the remaining stages still run (but the model, unless ArbitrateModel; a
	// Final stage's conclusion ends it as under First); a later conclusion that differs from the first (Compare) makes
	// the outcome a conflict, which the engine reports without acting on.
	Conservative Mode = "conservative"
)

// Options: the arbitration (zero = First) and the knowledge status of conclusions.
type Options struct {
	Mode Mode
	// ArbitrateModel: under Conservative, a model stage (kind ai) after the first conclusion runs too; off = it is
	// never called only to arbitrate.
	ArbitrateModel bool
	// Status: the knowledge entry behind a model-free conclusion ("<id>@<version>") and its status (EntryShadow,
	// EntryDemoted; anything else concludes). nil = off (knowledge_runtime.shadow): every conclusion stands as before.
	// The stages choose among active entries themselves; this is the backstop for a conclusion that still is not.
	Status func(contract.Diagnosis) (ref, status string)
}

// Knowledge statuses that keep a model-free conclusion from concluding (design §7.6).
const (
	EntryShadow  = "shadow"
	EntryDemoted = "demoted"
)

// Step: what one stage did.
type Step struct {
	Stage   string
	Outcome string // Concluded | Abstained | Faulted | Failed
	Reasons []string
}

// Outcome: the chain's result. Winner: the stage that concluded first (nil = every stage abstained); Result: its
// answer (on an error: what the failing stage returned). Conservative only: Others, the later conclusions in order;
// Conflict, one of them differs from the Winner's; Confidence, the highest of the Winner's and the agreeing ones.
type Outcome struct {
	Winner     Stage
	Result     Result
	Steps      []Step
	Others     []Later
	Conflict   bool
	Confidence float64
	Shadow     []contract.Shadow // every stage's Result.Shadow, in order (also traced)
}

// Later: a later stage's conclusion and how it compares with the first (Compare).
type Later struct {
	Stage   string
	Result  Result
	Compare string
}

// Compare: Agrees, Conflicts, or Concluded when either has no conclusion (the model's "nothing verifiable" is no
// opinion). Two conclusions about the same symptom (target: its target) conflict when the place of the cause differs
// (Where when both state one, else Category) or the entity it is in (the diagnosis's Target, else the symptom's:
// kind, namespace, name). Confidence is not read.
func Compare(a, b *contract.Diagnosis, target contract.Target) string {
	if a.Conclusion == nil || b.Conclusion == nil {
		return Concluded
	}
	ca, cb, ta, tb := a.Conclusion, b.Conclusion, target, target
	place := ca.Category != cb.Category
	if ca.Where != "" && cb.Where != "" {
		place = ca.Where != cb.Where
	}
	if a.Target != nil {
		ta = *a.Target
	}
	if b.Target != nil {
		tb = *b.Target
	}
	if place || ta.Kind != tb.Kind || ta.Namespace != tb.Namespace || ta.Name != tb.Name {
		return Conflicts
	}
	return Agrees
}

// Reasons: every reason of the steps, in order (the "no conclusion" diagnosis's).
func (o Outcome) Reasons() []string {
	var out []string
	for _, s := range o.Steps {
		out = append(out, s.Reasons...)
	}
	return out
}

// Run: the stages in order, each under supervise.Call with its policy's bound, each step traced; the first that
// concludes ends it. A fault is an abstention (or, FaultEnds, the error); the pass's own cancellation is an error.
func Run(ctx context.Context, stages []Stage, in Input, timeouts supervise.Timeouts) (Outcome, error) {
	return RunWith(ctx, stages, in, timeouts, Options{})
}

// RunWith: Run under the arbitration opt. Conservative: after the first conclusion the remaining stages run too (a
// model stage only with ArbitrateModel; a Final stage's conclusion still ends it), each later conclusion is compared
// with the first and traced as agrees / conflicts, and a last trace step (Arbitration) records agreed / conflict /
// single. An error of a later stage ends the diagnosis as it does before a conclusion.
func RunWith(ctx context.Context, stages []Stage, in Input, timeouts supervise.Timeouts, opt Options) (Outcome, error) {
	var out Outcome
	rec := trace.FromContext(ctx)
	for _, st := range stages {
		p := PolicyOf(st)
		step := Step{Stage: st.Name()}
		if out.Winner != nil && p.Kind == supervise.AI && !opt.ArbitrateModel {
			step.Outcome = Skipped // never a model call only to arbitrate
			out.Steps = append(out.Steps, step)
			rec.Step(traceStep(step))
			continue
		}
		cctx := ctx
		if p.Detached {
			cctx = context.WithoutCancel(ctx)
		}
		stepIn := Input{Symptom: in.Symptom, Prior: append([]Step(nil), out.Steps...)}
		res, err := supervise.Call(cctx, p.Kind, p.Name, timeouts.Of(p.Kind), func(ctx context.Context) (Result, error) {
			return st.Run(ctx, stepIn)
		})
		if err == nil && res.Concludes() && opt.Status != nil && p.Kind != supervise.AI {
			res = byStatus(res, opt.Status)
		}
		out.Shadow = append(out.Shadow, res.Shadow...)
		for _, sh := range res.Shadow {
			rec.Shadow(trace.Shadow{Stage: st.Name(), Shadow: sh})
		}
		var f *supervise.Fault
		switch {
		case err != nil && errors.As(err, &f) && f.Kind == p.Kind && f.Name == p.Name && f.Cause != supervise.Cancelled && !p.FaultEnds:
			step.Outcome = Faulted // this stage's own call: it abstains
			if p.FaultReasons != nil {
				step.Reasons = p.FaultReasons(f)
			}
		case err != nil:
			step.Outcome, step.Reasons = Failed, []string{err.Error()}
			out.Steps, out.Result = append(out.Steps, step), res
			rec.Step(traceStep(step))
			if p.Err != nil {
				err = p.Err(err)
			}
			return out, err
		case res.Concludes() && out.Winner == nil:
			step.Outcome, step.Reasons = Concluded, res.Reasons
			out.Steps, out.Winner, out.Result, out.Confidence = append(out.Steps, step), st, res, res.Confidence
			rec.Step(traceStep(step))
			if opt.Mode != Conservative || p.Final {
				return out, nil
			}
			continue
		case res.Concludes():
			c := Later{Stage: st.Name(), Result: res, Compare: Compare(out.Result.Diagnosis, res.Diagnosis, in.Symptom.Target)}
			step.Outcome, step.Reasons = c.Compare, res.Reasons
			if c.Compare == Agrees {
				out.Confidence = max(out.Confidence, res.Confidence)
			}
			out.Conflict = out.Conflict || c.Compare == Conflicts
			out.Others = append(out.Others, c)
		default:
			step.Outcome, step.Reasons = Abstained, res.Reasons
		}
		out.Steps = append(out.Steps, step)
		rec.Step(traceStep(step))
	}
	if opt.Mode == Conservative && out.Winner != nil {
		rec.Step(traceStep(arbitration(out)))
	}
	return out, nil
}

// byStatus: a model-free conclusion under its entry's status. Shadow: an abstention that records the conclusion it
// would have given. Demoted: an abstention, nothing recorded. Else (active, no entry): as it is.
func byStatus(res Result, status func(contract.Diagnosis) (string, string)) Result {
	r := Result{Shadow: res.Shadow}
	switch ref, st := status(*res.Diagnosis); st {
	case EntryShadow:
		r.Reasons, r.Shadow = []string{i18n.T("dg.entry-shadow", ref)}, append(r.Shadow, contract.ShadowOf(ref, *res.Diagnosis))
	case EntryDemoted:
		r.Reasons = []string{i18n.T("dg.entry-demoted", ref)}
	default:
		return res
	}
	return r
}

// arbitration: the trace step of the conservative arbitration: its outcome and each later conclusion's comparison.
func arbitration(o Outcome) Step {
	s := Step{Stage: Arbitration, Outcome: Single}
	for _, c := range o.Others {
		s.Reasons = append(s.Reasons, c.Stage+": "+c.Compare)
		if c.Compare == Agrees {
			s.Outcome = Agreed
		}
	}
	if o.Conflict {
		s.Outcome = Conflict
	}
	s.Reasons = append(s.Reasons, fmt.Sprintf("first: %s, confidence %.2f", o.Winner.Name(), o.Confidence))
	return s
}

func traceStep(s Step) trace.Step {
	return trace.Step{Name: s.Stage, Outcome: s.Outcome, Reasons: s.Reasons}
}

// Select: the stages of order, by name, from the available ones. An unknown or repeated name is an error (a
// configuration error: the server checks the configured order at load).
func Select(order []string, available []Stage) ([]Stage, error) {
	by := map[string]Stage{}
	for _, s := range available {
		by[s.Name()] = s
	}
	seen := map[string]bool{}
	out := make([]Stage, 0, len(order))
	for _, n := range order {
		s, ok := by[n]
		switch {
		case !ok:
			return nil, fmt.Errorf("pipeline.diagnose: unknown stage %q (available: %v)", n, Names(available))
		case seen[n]:
			return nil, fmt.Errorf("pipeline.diagnose: stage %q twice", n)
		}
		seen[n] = true
		out = append(out, s)
	}
	return out, nil
}

// Names: the names of stages, in order.
func Names(stages []Stage) []string {
	out := make([]string, len(stages))
	for i, s := range stages {
		out[i] = s.Name()
	}
	return out
}
