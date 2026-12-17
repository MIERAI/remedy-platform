package server

// The incident trace and its replay (internal/trace, design §6.27, architecture v2 step A0). Build wraps the
// boundaries when trace.enabled; Replay rebuilds the same diagnosis pipeline from the configuration with every input
// answered from a trace and runs the loop's own diagnose step over the recorded incident.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/diagnose"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/recentcommit"
	"github.com/MIERAI/remedy-platform/internal/store"
	"github.com/MIERAI/remedy-platform/internal/trace"
	"github.com/MIERAI/remedy-platform/internal/verify"
)

// TraceConfig: trace (nil / enabled false = off: nothing is wrapped, byte for byte as before).
type TraceConfig struct {
	Enabled bool `yaml:"enabled"`
	// Dir: where the per-incident files go (default <state>/traces: the instance's own in-flight data, next to the
	// store; never the ledger, which is a git repository published through PRs).
	Dir string `yaml:"dir,omitempty"`
}

func (c *Config) traceOn() bool { return c.Trace != nil && c.Trace.Enabled }

func (c *Config) checkTrace() error {
	if !c.traceOn() {
		return nil
	}
	if c.Trace.Dir == "" && c.State == "" {
		return fmt.Errorf("trace: dir (or state) is required")
	}
	return nil
}

// tracer: the configured tracer (nil = off).
func (c *Config) tracer() *trace.Tracer {
	if !c.traceOn() {
		return nil
	}
	dir := c.Trace.Dir
	if dir == "" {
		dir = filepath.Join(c.State, "traces")
	}
	return &trace.Tracer{Dir: c.Path(dir), Config: c.hash()}
}

// hash: of the configuration as loaded (informational: a replay under another configuration says so).
func (c *Config) hash() string {
	b, err := yaml.Marshal(c)
	if err != nil {
		return ""
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:8])
}

// modelFreeStageNames: the names of modelFreeStages, in the same order.
func (c *Config) modelFreeStageNames() []string {
	var out []string
	if c.differentialOn() {
		out = append(out, "differential")
	}
	if c.DepLocalization != nil {
		out = append(out, "dep_localization")
	}
	if c.ActionPolicy.RevertRecentCommit {
		out = append(out, recentcommit.StageName)
	}
	return out
}

// traceDiagnoser: the engine with its sources, stages and AI fallback (model, sources) recording; the engine as a
// whole records its output. tr nil = eng unchanged. Build and Replay both go through it.
// Every diagnosis (and every stage's, where the trace records it) carries the knowledge entry behind its conclusion
// (knowledge.go).
func (c *Config) traceDiagnoser(tr *trace.Tracer, eng *diagnose.Engine, aiFB *AIFallback) port.Diagnoser {
	entries := c.entrySet(eng)
	eng.Entry = entries.EntryOf
	eng.Arbitration.Status = c.entryStatus(entries) // knowledge.go: nil unless knowledge_runtime.shadow
	if tr == nil {
		return eng
	}
	eng.Sources = tr.Sources(eng.Sources)
	for i, st := range eng.Stages {
		if f, ok := st.(diagnose.FuncStage); ok {
			f.F = tr.Stages([]string{f.N}, []trace.StageFunc{stageEntries(f.F, entries)})[0]
			eng.Stages[i] = f
		}
	}
	if aiFB != nil {
		aiFB.D.Model, aiFB.D.Sources = tr.Model(aiFB.D.Model), tr.Sources(aiFB.D.Sources)
		if aiFB.Escalate != nil {
			aiFB.Escalate.Model, aiFB.Escalate.Sources = tr.Model(aiFB.Escalate.Model), tr.Sources(aiFB.Escalate.Sources)
		}
		eng.Fallback = tr.Diagnoser("ai", eng.Fallback)
	}
	return tr.Diagnoser("engine", eng)
}

// traceGate: g recording (nil tracer or gate = g).
func traceGate(tr *trace.Tracer, g diagnose.Gate) diagnose.Gate {
	if tr == nil || g == nil {
		return g
	}
	return tr.Gate(g)
}

// traceBegin: the start of one traced handling in diagnose; the returned func records the decision (nil tracer: a
// no-op, ctx unchanged).
func (s *Server) traceBegin(ctx context.Context, inc port.Incident, now time.Time) (context.Context, func(*port.Incident)) {
	if s.d.Trace == nil {
		return ctx, func(*port.Incident) {}
	}
	ctx, rec := s.d.Trace.Begin(ctx, inc, now, s.o.ReportOnly)
	return ctx, func(inc *port.Incident) {
		d := trace.Decision{State: inc.State}
		if inc.Diagnosis != nil {
			d.Verdict = trace.VerdictOf(*inc.Diagnosis)
			if s.o.ReportOnly && inc.State == StateDiagnosing {
				d.State = StateReportOnly // reportOnly ends it on its own copy
			}
		}
		if inc.Outcome != nil {
			d.Outcome, d.OutcomeNote = inc.Outcome.State, inc.Outcome.Note
		}
		if err := rec.End(d); err != nil {
			s.d.Log.Warn("trace", "incident", inc.ID, "err", err)
		}
	}
}

// tracedProposer: the proposer's input and output written to the incident's trace (PR mode).
type tracedProposer struct {
	P  Proposer
	tr *trace.Tracer
}

func (t tracedProposer) Propose(ctx context.Context, inc port.Incident) (ProposeResult, error) {
	res, err := t.P.Propose(ctx, inc)
	p := &trace.Propose{Held: res.Held, ReportOnly: res.ReportOnly}
	if err != nil {
		p.Err = err.Error()
	}
	if inc.Diagnosis != nil {
		p.Input = trace.VerdictOf(*inc.Diagnosis)
	}
	if pr := res.Proposal; pr != nil {
		p.Proposal, p.Track, p.Change = pr.ID, pr.Track, pr.Change.Plugin+"/"+pr.Change.Op
	}
	if res.PR != nil {
		p.PR = firstNonEmpty(res.PR.URL, res.PR.ID)
	}
	_ = t.tr.Record(inc.ID, trace.Event{Kind: trace.KindPropose, Propose: p})
	return res, err
}

func traceProposer(tr *trace.Tracer, p Proposer) Proposer {
	if tr == nil || p == nil {
		return p
	}
	return tracedProposer{P: p, tr: tr}
}

// ReplayResult: one attempt replayed.
type ReplayResult struct {
	Incident string
	Attempt  int
	Skipped  string // why it was not replayed (incomplete attempt)
	Diffs    []trace.Diff
	Proposed []string // propose records of the attempt (not re-run)
	Config   string   // the recorded configuration hash when it differs from the replay's
}

// Replay re-runs the diagnosis and decision of every attempt with no cluster, no Prometheus and no model: context
// providers apply what was recorded, sources and the model answer from the trace, the accuracy gate answers what the
// ledger answered then. The rules, trees, stages, decide and the loop's own diagnose step are today's code under c.
func Replay(ctx context.Context, c *Config, attempts []trace.Attempt) ([]ReplayResult, error) {
	var out []ReplayResult
	for _, a := range attempts {
		r, err := ReplayAttempt(ctx, c, a)
		if err != nil {
			return out, fmt.Errorf("%s #%d: %w", a.Incident, a.N, err)
		}
		out = append(out, r)
	}
	return out, nil
}

// ReplayAttempt replays one attempt.
func ReplayAttempt(ctx context.Context, c *Config, a trace.Attempt) (ReplayResult, error) {
	return replayAttempt(ctx, c, a, nil)
}

// liveRun: what a replay with the configured model (live != nil, replay_live.go) collects besides the comparison.
type liveRun struct {
	replayed []trace.Event // the replay's own events (model calls with their prompt hashes, the decision)
	misses   []string      // inputs the trace does not hold (queries the model asked that the recording did not)
	calls    []contract.AICall

	answer               []string       // sources whose unrecorded queries the configured source answers
	unrecorded, answered map[string]int // per source (trace.Player.Unrecorded / Answered)
}

// replayAttempt replays one attempt. live nil: every model answers from the trace (remedy replay). live non-nil:
// the configured model(s) of c answer, the prompts built by today's code from the recorded evidence; the calls and the
// replay's events are left in live.
func replayAttempt(ctx context.Context, c *Config, a trace.Attempt, live *liveRun) (ReplayResult, error) {
	res := ReplayResult{Incident: a.Incident, Attempt: a.N}
	for _, e := range a.Of(trace.KindPropose) {
		p := e.Propose
		res.Proposed = append(res.Proposed, firstNonEmpty(p.PR, p.Proposal, p.Held, p.ReportOnly, p.Err))
	}
	b := a.Begin()
	if b == nil || a.Decision() == nil {
		res.Skipped = "incomplete attempt (no begin or no decision)"
		return res, nil
	}
	if h := c.hash(); b.Config != "" && b.Config != h {
		res.Config = b.Config
	}
	player := trace.NewPlayer(a)
	if live != nil && len(live.answer) > 0 {
		player.AnswerUnrecorded(live.answer, b.Now)
	}
	var replayed []trace.Event
	tr := &trace.Tracer{Sink: func(e trace.Event) { replayed = append(replayed, e) }, Now: func() time.Time { return b.Now }}

	srcs, _, err := c.BuildSources() // configured clients, never queried: they give the query help the prompt shows
	if err != nil {
		return res, err
	}
	eng, err := ruleEngine(c, player.Sources(srcs))
	if err != nil {
		return res, err
	}
	var aiFB *AIFallback
	if c.AI != nil {
		var closeModel func() error
		if aiFB, closeModel, err = c.BuildAI(); err != nil {
			return res, err
		}
		defer func() { _ = closeModel() }()
		if live == nil {
			aiFB.D.Model, aiFB.D.Sources = player.Model(aiFB.D.Model.ID()), player.Sources(aiFB.D.Sources)
			if aiFB.Escalate != nil {
				aiFB.Escalate.Model, aiFB.Escalate.Sources = player.Model(aiFB.Escalate.Model.ID()), player.Sources(aiFB.Escalate.Sources)
			}
		} else { // the configured models answer; the evidence still comes from the trace
			models := []port.Model{aiFB.D.Model}
			aiFB.D.Sources = player.Sources(aiFB.D.Sources)
			if aiFB.Escalate != nil {
				models = append(models, aiFB.Escalate.Model)
				aiFB.Escalate.Sources = player.Sources(aiFB.Escalate.Sources)
			}
			defer func() {
				for _, m := range models {
					live.calls = append(live.calls, callsSince(m, 0, "")...)
				}
			}()
		}
		aiFB.RunsDir, aiFB.MaxPerDay, aiFB.BudgetPerDay, aiFB.Usage = "", 0, 0, nil
		aiFB.Now = func() time.Time { return b.Now }
		eng.Fallback = aiFB
		if len(a.Of(trace.KindGate)) > 0 { // the live engine had a gate (a ledger): what it answered is replayed
			// coldstart.go: the kind of the gate's decision as on a freshly installed instance (an empty ledger)
			eng.Gate = c.gate(c.coldStartGate(traceGate(tr, player.Gate()), c.accuracy(emptyLedger{}).VerdictModel), slog.New(slog.DiscardHandler))
		}
	}
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		return res, err
	}
	defer st.Close()
	d := Deps{Context: player.Contexts(), Diagnoser: c.gateTierDiagnoser(c.traceDiagnoser(tr, eng, aiFB)), Store: st, Trace: tr,
		Reporter: discardReporter{}, Proposer: replayOnly{}, Forge: replayOnly{}, Verifier: nil,
		Log: slog.New(slog.DiscardHandler), Now: func() time.Time { return b.Now }}
	if !b.ReportOnly {
		d.Verifier = &verify.Verifier{}
	}
	srv, err := New(d, Options{ReportOnly: b.ReportOnly, PolicyTier: c.PolicyTier(), Allow: c.AllowPolicy(), Timeouts: c.timeouts()})
	if err != nil {
		return res, err
	}
	var r Report
	srv.diagnose(ctx, &r, b.Incident, b.Now)
	res.Diffs = trace.Compare(a, replayed, player.Misses())
	if live != nil {
		live.replayed, live.misses = replayed, player.Misses()
		live.unrecorded, live.answered = player.Unrecorded(), player.Answered()
	}
	return res, nil
}

// discardReporter: report-only mode's reports are not written in a replay.
type discardReporter struct{}

func (discardReporter) Report(context.Context, port.Incident) (string, error)          { return "", nil }
func (discardReporter) Closed(context.Context, port.Incident, time.Time, string) error { return nil }

// replayOnly: the proposer and forge of a replay (the diagnose step never calls them; act is not run).
type replayOnly struct{ port.Forge }

var errReplay = errors.New("replay: not available")

func (replayOnly) Propose(context.Context, port.Incident) (ProposeResult, error) {
	return ProposeResult{}, errReplay
}

// ReplayClean: no differences in any attempt.
func ReplayClean(rs []ReplayResult) bool {
	for _, r := range rs {
		if len(r.Diffs) > 0 {
			return false
		}
	}
	return true
}
