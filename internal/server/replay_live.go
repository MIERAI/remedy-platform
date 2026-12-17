package server

// Replay with a live model (remedy replay --live-model): the recorded incidents re-diagnosed by today's code with the
// configured model answering. The evidence is the trace's (context changes, every source query, the accuracy gate's
// answers), the prompts are built from it by today's prompt builder and vocabulary, and the rest of the pipeline
// (rules, stages, the AI's own checks, decide) is today's code. What it measures: the effect of a prompt, vocabulary or
// other model-side change on recorded incidents, without a cluster.
//
// Limits: a query the model asks that the recorded run did not ask has no answer (the model gets an error, the line
// counts it as unrecorded_queries, per source in unrecorded_by_source) — unless LiveOptions.Answer names its source:
// then the replayed configuration's own source answers it (pointed at a copy of the evidence: a Prometheus on the
// run's TSDB copy, a kubectl / psql reading the frozen snapshot), counted in answered_by_source; an accuracy-gate question the recorded run did not ask (another category) is a gate
// error, which makes the decision report-only (gate_misses). The conclusion fields are not affected by either.

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/trace"
)

// LiveVerdict: the plain fields of one decision.
type LiveVerdict struct {
	State      string `json:"state"`
	By         string `json:"by,omitempty"`
	Category   string `json:"category,omitempty"`
	Where      string `json:"where,omitempty"`
	Origin     string `json:"origin,omitempty"`
	Culprit    string `json:"culprit,omitempty"` // conclusion.culprit_object, else the diagnosis's target "<kind>/<namespace>/<name>"
	Fix        string `json:"fix,omitempty"`     // "<plugin>/<op>"
	ReportOnly bool   `json:"report_only,omitempty"`
}

func liveVerdictOf(d *trace.Decision) *LiveVerdict {
	if d == nil {
		return nil
	}
	out := &LiveVerdict{State: d.State}
	if v := d.Verdict; v != nil {
		s := contract.ShadowOf("", contract.Diagnosis{Conclusion: v.Conclusion, Target: v.Target, Fix: v.Fix})
		out.By, out.Category, out.Where, out.Origin, out.Culprit, out.Fix = v.By, s.Category, s.Where, s.Origin, s.Culprit, s.Fix
		out.ReportOnly = v.ReportOnly
	}
	return out
}

// LiveResult: one attempt replayed with the live model (one JSONL line).
type LiveResult struct {
	Scenario string       `json:"scenario,omitempty"`
	Incident string       `json:"incident"`
	Attempt  int          `json:"attempt"`
	Recorded *LiveVerdict `json:"recorded,omitempty"`
	New      *LiveVerdict `json:"new,omitempty"`
	// Changed: the conclusion differs (category, where, origin, culprit or fix); the state alone does not count.
	Changed bool `json:"changed"`
	// FirstPromptSame: the first model prompt hashes like the recorded one (nonce ignored); nil = one side had no model
	// call. Unchanged code and configuration give true: the prompt is rebuilt from the recorded evidence.
	FirstPromptSame    *bool `json:"first_prompt_same,omitempty"`
	RecordedModelCalls int   `json:"recorded_model_calls"`
	ModelCalls         int   `json:"model_calls"`
	TokensIn           int   `json:"tokens_in"`
	TokensOut          int   `json:"tokens_out"`
	UnrecordedQueries  int   `json:"unrecorded_queries"` // asked, not recorded, not answered (an error to the model)
	// UnrecordedBySource: per source, the queries the trace did not hold (answered or not); AnsweredBySource: of
	// those, what the configured source answered (LiveOptions.Answer).
	UnrecordedBySource map[string]int `json:"unrecorded_by_source,omitempty"`
	AnsweredBySource   map[string]int `json:"answered_by_source,omitempty"`
	GateMisses         int            `json:"gate_misses"`
	Seconds            float64        `json:"seconds"`
	Error              string         `json:"error,omitempty"`
}

// LiveOptions: Timeout > 0 limits the whole attempt; Answer names the sources whose unrecorded queries the
// replayed configuration's own source answers (none: they fail, as recorded evidence only).
type LiveOptions struct {
	Timeout time.Duration
	Answer  []string
}

// ReplayLive replays one attempt with c's configured model(s) answering. Errors are in the result.
func ReplayLive(ctx context.Context, c *Config, a trace.Attempt, o LiveOptions) LiveResult {
	timeout := o.Timeout
	out := LiveResult{Incident: a.Incident, Attempt: a.N, Recorded: liveVerdictOf(a.Decision()), RecordedModelCalls: len(a.Of(trace.KindModel))}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	t0 := time.Now()
	live := liveRun{answer: o.Answer}
	res, err := replayAttempt(ctx, c, a, &live)
	if len(live.unrecorded) > 0 {
		out.UnrecordedBySource = live.unrecorded
	}
	if len(live.answered) > 0 {
		out.AnsweredBySource = live.answered
	}
	out.Seconds = time.Since(t0).Seconds()
	for _, call := range live.calls {
		out.TokensIn += call.TokensIn
		out.TokensOut += call.TokensOut
	}
	switch {
	case err != nil:
		out.Error = err.Error()
		return out
	case res.Skipped != "":
		out.Error = res.Skipped
		return out
	}
	var dec *trace.Decision
	var replayedModels []trace.Model
	for _, e := range live.replayed {
		switch {
		case e.Decision != nil:
			dec = e.Decision
		case e.Model != nil:
			replayedModels = append(replayedModels, *e.Model)
		}
	}
	out.ModelCalls = len(replayedModels)
	if rec := a.Of(trace.KindModel); len(rec) > 0 && len(replayedModels) > 0 {
		same := rec[0].Model.PromptSHA == replayedModels[0].PromptSHA
		out.FirstPromptSame = &same
	}
	for _, m := range replayedModels {
		if m.Err != "" && out.Error == "" {
			out.Error = "model: " + m.Err
		}
	}
	for _, m := range live.misses {
		switch {
		case strings.HasPrefix(m, "query "):
			out.UnrecordedQueries++
		case strings.HasPrefix(m, "gate "):
			out.GateMisses++
		}
	}
	if ctx.Err() != nil && out.Error == "" {
		out.Error = fmt.Sprintf("timeout after %s", timeout)
	}
	out.New = liveVerdictOf(dec)
	if out.New == nil && out.Error == "" {
		out.Error = "no decision"
	}
	if r, n := out.Recorded, out.New; r != nil && n != nil {
		out.Changed = r.Category != n.Category || r.Where != n.Where || r.Origin != n.Origin || r.Culprit != n.Culprit || r.Fix != n.Fix
	}
	return out
}

// ModelOverride: the model settings of --model-config (its ai: section) put over a replayed configuration's.
type ModelOverride struct {
	AI *struct {
		Model      string   `yaml:"model"`
		Command    []string `yaml:"command"`
		SystemFlag string   `yaml:"system_flag"`
		Timeout    Duration `yaml:"timeout"`
		Escalate   *struct {
			Model      string   `yaml:"model"`
			Command    []string `yaml:"command"`
			SystemFlag string   `yaml:"system_flag"`
			Timeout    Duration `yaml:"timeout"`
		} `yaml:"escalate"`
	} `yaml:"ai"`
}

// LoadModelOverride reads the ai: section of path (other sections are ignored).
func LoadModelOverride(path string) (*ModelOverride, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var o ModelOverride
	if err := yaml.Unmarshal(b, &o); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if o.AI == nil || o.AI.Model == "" {
		return nil, fmt.Errorf("%s: ai.model is required", path)
	}
	return &o, nil
}

// Apply puts the override's model, command, system flag and timeout over c.ai (and ai.escalate when both have one).
// A configuration without ai is left alone: its recorded run had no model, adding one would change the pipeline.
func (o *ModelOverride) Apply(c *Config) {
	if o == nil || o.AI == nil || c.AI == nil {
		return
	}
	a := *c.AI
	a.Model, a.Command, a.SystemFlag = o.AI.Model, append([]string(nil), o.AI.Command...), o.AI.SystemFlag
	if o.AI.Timeout > 0 {
		a.Timeout = o.AI.Timeout
	}
	if e, oe := a.Escalate, o.AI.Escalate; e != nil && oe != nil {
		ec := *e
		ec.Model, ec.Command, ec.SystemFlag = oe.Model, append([]string(nil), oe.Command...), oe.SystemFlag
		if oe.Timeout > 0 {
			ec.Timeout = oe.Timeout
		}
		a.Escalate = &ec
	}
	c.AI = &a
}
