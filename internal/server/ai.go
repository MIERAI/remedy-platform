package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/context/activity"
	"github.com/MIERAI/remedy-platform/internal/context/alertrule"
	"github.com/MIERAI/remedy-platform/internal/context/dbstate"
	"github.com/MIERAI/remedy-platform/internal/context/externalactors"
	"github.com/MIERAI/remedy-platform/internal/context/kubestate"
	"github.com/MIERAI/remedy-platform/internal/context/peerdiff"
	"github.com/MIERAI/remedy-platform/internal/context/siblings"
	"github.com/MIERAI/remedy-platform/internal/context/signals"
	"github.com/MIERAI/remedy-platform/internal/context/workloadspec"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/deploc"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/source/kubelogs"
	"github.com/MIERAI/remedy-platform/internal/source/kubeobj"
	"github.com/MIERAI/remedy-platform/internal/source/pgobserve"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
	"github.com/MIERAI/remedy-platform/internal/source/traces"
)

// ErrAIQuota: the day's AI diagnoses are used up; the incident is retried on a later pass.
var ErrAIQuota = errors.New("AI 诊断今日额度已用完, 之后的轮次再试")

// AIFallback: the AI diagnoser as the rule engine's fallback. It keeps the last run per symptom so the
// report can show what the model queried, enforces the daily quota, and votes when Samples > 1.
type AIFallback struct {
	D         *ai.Diagnoser
	Samples   int
	MaxPerDay int
	// BudgetPerDay: USD of all models per UTC day (0 = none).
	BudgetPerDay float64
	// RunsDir: every run is also written there as JSON (ai.runs_dir; "" = not kept).
	RunsDir string
	Now     func() time.Time
	// Usage: the day's calls across processes (store + ledger); nil = this process only.
	Usage UsageCounter

	// Escalation (ai.escalate, optional): the second model, when to use it, and its own daily caps.
	Escalate             *ai.Diagnoser
	EscalatePolicy       ai.EscalationPolicy
	EscalateMaxPerDay    int
	EscalateBudgetPerDay float64
	// EscalateReserve: an escalation starts only when this much of its daily budget is left (default 0.5 USD):
	// one diagnosis can cost that much, the model's process budget stops the rest.
	EscalateReserve float64

	mu      sync.Mutex
	day     string
	used    int
	escUsed int
	usage   UsageStats // the day's usage as of the current diagnosis (Usage)
	runs    map[string]*ai.Run
}

var _ port.Diagnoser = (*AIFallback)(nil)

// callLog: models that keep a call log (ai.CommandModel).
type callLog interface {
	NCalls() int
	CallsSince(n int) []contract.AICall
}

func nCalls(m port.Model) int {
	if l, ok := m.(callLog); ok {
		return l.NCalls()
	}
	return 0
}

func callsSince(m port.Model, n int, purpose string) []contract.AICall {
	l, ok := m.(callLog)
	if !ok {
		return nil
	}
	cs := l.CallsSince(n)
	for i := range cs {
		cs[i].Purpose = purpose
	}
	return cs
}

// markStarts: the first call of each diagnosis run counts as a diagnosis (max_per_day).
func markStarts(cs []contract.AICall) []contract.AICall {
	if len(cs) > 0 {
		cs[0].Start = true
	}
	return cs
}

func (f *AIFallback) Diagnose(ctx context.Context, s contract.Symptom) (contract.Diagnosis, error) {
	now := time.Now
	if f.Now != nil {
		now = f.Now
	}
	f.mu.Lock()
	if day := now().UTC().Format("2006-01-02"); day != f.day {
		f.day, f.used, f.escUsed = day, 0, 0
	}
	used, usd := f.used, 0.0
	f.mu.Unlock()
	if f.Usage != nil {
		u, err := f.Usage.Today(ctx, now())
		if err != nil {
			return contract.Diagnosis{}, fmt.Errorf("ai usage: %w", err)
		}
		f.mu.Lock()
		f.usage = u
		f.mu.Unlock()
		used, usd = u.Diagnoses, u.USD
	}
	if f.MaxPerDay > 0 && used >= f.MaxPerDay {
		return contract.Diagnosis{}, fmt.Errorf("%w (%d/天)", ErrAIQuota, f.MaxPerDay)
	}
	if f.BudgetPerDay > 0 && usd >= f.BudgetPerDay {
		return contract.Diagnosis{}, fmt.Errorf("%w (今日已花 $%.2f, 上限 $%.2f)", ErrAIQuota, usd, f.BudgetPerDay)
	}
	f.mu.Lock()
	f.used++
	f.mu.Unlock()

	ctx, recorded := ai.WithCallRecord(ctx) // this diagnosis's calls only (diagnoses may run concurrently)
	var primary ai.Runner = f.D
	if f.Samples > 1 {
		primary = &ai.Vote{D: f.D, K: f.Samples}
	}
	if f.Escalate != nil {
		primary = &ai.Escalator{Primary: primary, PrimaryModel: f.D.Model.ID(), Escalate: f.Escalate,
			Policy: f.EscalatePolicy, Admit: f.admitEscalation}
	}
	run, err := primary.Run(ctx, s)
	if run == nil {
		return contract.Diagnosis{}, err
	}
	calls := splitCalls(recorded(), f.D.Model.ID(), f.Escalate)
	run.Diagnosis.Cost = contract.CostOf(calls)
	f.mu.Lock()
	if f.runs == nil {
		f.runs = map[string]*ai.Run{}
	}
	if len(f.runs) > 100 { // reports take their run right away; this only bounds leftovers
		f.runs = map[string]*ai.Run{}
	}
	f.runs[s.ID] = run
	f.mu.Unlock()
	f.keep(s, run, now())
	return run.Diagnosis, err
}

// admitEscalation: the escalation model's own daily caps ("" = go ahead, counted). With a daily budget the
// model's process budget is set to what is left, so one run cannot go far past the cap either.
func (f *AIFallback) admitEscalation() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := f.Escalate.Model.ID()
	n, usd := f.escUsed, 0.0
	if f.Usage != nil {
		m := f.usage.ByModel[id]
		n, usd = max(n, m.Diagnoses), m.USD
	}
	if f.EscalateMaxPerDay > 0 && n >= f.EscalateMaxPerDay {
		return i18n.T("esc.quota", f.EscalateMaxPerDay)
	}
	if f.EscalateBudgetPerDay > 0 {
		reserve := f.EscalateReserve
		if reserve <= 0 {
			reserve = 0.5
		}
		left := f.EscalateBudgetPerDay - usd
		if left < reserve {
			return i18n.T("esc.budget", max(left, 0), f.EscalateBudgetPerDay, reserve)
		}
		if b, ok := f.Escalate.Model.(interface {
			Spent() float64
			SetBudget(float64)
		}); ok {
			b.SetBudget(b.Spent() + left)
		}
	}
	f.escUsed++
	if f.usage.ByModel == nil {
		f.usage.ByModel = map[string]ModelUsage{}
	}
	f.usage.ByModel[id] = ModelUsage{Diagnoses: n + 1, USD: usd}
	return ""
}

// Take returns (and forgets) the last run for a symptom.
func (f *AIFallback) Take(symptomID string) *ai.Run {
	if f == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.runs[symptomID]
	delete(f.runs, symptomID)
	return r
}

// BuildAI creates the AI fallback from the ai section: its own read-only Prometheus clients (series
// listing on, query length capped), the model command, and the incident docs from the symptom.
// The returned func removes the model's temp directory.
func (c *Config) BuildAI() (*AIFallback, func() error, error) {
	a := c.AI
	if a == nil {
		return nil, nil, errors.New("no ai section")
	}
	allowed := ai.SourceMap{}
	for _, n := range a.Sources {
		p, err := c.promSource(n, prometheus.WithSeriesText(a.seriesText()), prometheus.WithMaxQueryLen(a.maxQueryLen()))
		if err != nil {
			return nil, nil, err
		}
		allowed[n] = p
	}
	sources := append([]string(nil), a.Sources...)
	if l := c.Logs; l != nil && (l.AI == nil || *l.AI) && allowed[kubelogs.SourceName] == nil { // design §6.17
		allowed[kubelogs.SourceName] = &kubelogs.Source{R: c.logsReader()}
		sources = append(sources, kubelogs.SourceName)
	}
	if o := c.DbObserve; o != nil && allowed[pgobserve.SourceName] == nil {
		allowed[pgobserve.SourceName] = &pgobserve.Source{Command: o.Command, Free: o.FreeSQL, Raw: o.Raw, R: pgobserve.Exec{Timeout: time.Duration(o.Timeout), Header: o.FreeSQL}}
		sources = append(sources, pgobserve.SourceName)
	}
	if k := c.KubeObjects; k != nil && allowed[kubeobj.SourceName] == nil {
		allowed[kubeobj.SourceName] = &kubeobj.Source{Extra: k.ExtraKinds, Broad: k.Broad, Raw: k.Raw, F: kubeobj.Kubectl{Bin: k.Kubectl, Kubeconfig: c.Path(k.Kubeconfig), Context: k.Context, Timeout: time.Duration(k.Timeout)}}
		sources = append(sources, kubeobj.SourceName)
	}
	if t := c.Traces; t != nil && (t.AI == nil || *t.AI) && allowed[traces.SourceName] == nil { // design §6.21
		allowed[traces.SourceName] = c.tracesSource()
		sources = append(sources, traces.SourceName)
	}
	m, err := ai.NewCommandModel(modelConfig(a.Model, a.Command, a.SystemFlag, a.Timeout, a.Budget))
	if err != nil {
		return nil, nil, err
	}
	d := &ai.Diagnoser{
		Model: m, Sources: allowed, Allowed: append([]string(nil), sources...), Docs: AlertDocs,
		MaxTurns: a.MaxTurns, MaxQueries: a.MaxQueries, MaxExprLen: a.maxQueryLen(), Challenge: a.Challenge,
		TemplateFixes: axisrules.TemplateMode(a.TemplateFixes), PolicyTier: c.PolicyTier(), NoEvidenceTrace: a.EvidenceTrace != nil && !*a.EvidenceTrace,
		Allow: c.AllowPolicy(), Vocab: c.VocabOf(), Fixes: c.FixesOf(),
	}
	de, deMode, err := c.domainExperts()
	if err != nil {
		_ = m.Close()
		return nil, nil, err
	}
	if de != nil {
		d.Domain, d.DiscriminateMode = de, deMode
	}
	fb := &AIFallback{D: d, Samples: a.Samples, MaxPerDay: a.MaxPerDay, BudgetPerDay: a.BudgetPerDay, RunsDir: c.Path(a.RunsDir)}
	if a.RunsDir == "" {
		fb.RunsDir = ""
	}
	if e := a.Escalate; e != nil {
		em, err := ai.NewCommandModel(modelConfig(e.Model, e.Command, e.SystemFlag, e.Timeout, e.Budget))
		if err != nil {
			_ = m.Close()
			return nil, nil, fmt.Errorf("ai.escalate: %w", err)
		}
		turns := e.MaxTurns
		if turns == 0 {
			turns = a.MaxTurns
		}
		fb.Escalate = &ai.Diagnoser{
			Model: em, Sources: allowed, Allowed: append([]string(nil), sources...), Docs: AlertDocs,
			MaxTurns: turns, MaxQueries: e.maxQueries(), MaxExprLen: a.maxQueryLen(),
			TemplateFixes: axisrules.TemplateMode(a.TemplateFixes), PolicyTier: c.PolicyTier(), NoEvidenceTrace: d.NoEvidenceTrace,
			Allow: c.AllowPolicy(), Vocab: c.VocabOf(), Fixes: c.FixesOf(),
		}
		if de != nil { // the escalation model gets the same triage and experts
			fb.Escalate.Domain, fb.Escalate.DiscriminateMode = de, deMode
		}
		fb.EscalatePolicy, fb.EscalateMaxPerDay = e.policy(), e.MaxPerDay
		fb.EscalateBudgetPerDay, fb.EscalateReserve = e.BudgetPerDay, e.Reserve
		return fb, func() error { return errors.Join(m.Close(), em.Close()) }, nil
	}
	return fb, m.Close, nil
}

// AlertDocs: what the model learns about the incident besides kind / target / summary: when it
// started (queries are evaluated then) and the alert's labels and annotations. Context providers have
// already enriched the symptom. The platform's own remedy.* annotations are rendered separately.
func AlertDocs(s contract.Symptom) map[string]string {
	var b strings.Builder
	if ev := contract.EvalAt(s); ev.IsZero() {
		fmt.Fprintf(&b, "starts_at: %s (every query and claim is evaluated at this time)\nsource: %s\n", s.StartsAt.UTC().Format(time.RFC3339), s.Source)
	} else {
		// design §4.2「证据的时刻」: the alert start is often too early (a pod-not-ready alert fires seconds after the pod
		// was created); queries default to the moment this diagnosis started, "at":"start" asks for the alert's start.
		fmt.Fprintf(&b, "starts_at: %s (when the alert started; a query or claim with \"at\":\"start\" is evaluated at this time)\n"+
			"eval_at: %s (now: when this diagnosis started, %s after the start; every query and claim WITHOUT \"at\" is evaluated at this time)\n"+
			"source: %s\n", s.StartsAt.UTC().Format(time.RFC3339), ev.Format(time.RFC3339), ev.Sub(s.StartsAt).Round(time.Second), s.Source)
	}
	if t := s.Target; t.Kind != "" {
		fmt.Fprintf(&b, "target: kind=%s namespace=%s name=%s", t.Kind, t.Namespace, t.Name)
		if t.API != "" {
			fmt.Fprintf(&b, " api=%s", t.API)
		}
		b.WriteString("\n")
	}
	writeMap := func(title string, m map[string]string) {
		keys := make([]string, 0, len(m))
		for k := range m {
			if !strings.HasPrefix(k, "remedy.") {
				keys = append(keys, k)
			}
		}
		if len(keys) == 0 {
			return
		}
		sort.Strings(keys)
		b.WriteString(title + ":\n")
		for _, k := range keys {
			v := m[k]
			if len(v) > 300 {
				v = v[:300] + "…"
			}
			fmt.Fprintf(&b, "  %s=%s\n", k, v)
		}
	}
	writeMap("labels", s.Labels)
	writeMap("annotations", s.Annotations)
	docs := map[string]string{"alert": b.String()}
	if r := s.Annotations[alertrule.Annotation]; r != "" {
		docs["alert_rule"] = "The alerting rule(s) behind this alert — the expression is what the alert judges:\n" + r
	}
	if r := s.Annotations[contract.AnnotationRecentChange]; r != "" {
		docs["recent_change"] = r
	}
	if r := s.Annotations[workloadspec.AnnotationSpec]; r != "" {
		docs["workload_spec"] = r
	}
	if r := s.Annotations[signals.AnnotationLoad]; r != "" {
		docs["load"] = r
	}
	if r := s.Annotations[signals.AnnotationProbes]; r != "" {
		docs["probes"] = r
	}
	if r := s.Annotations[kubelogs.Annotation]; r != "" {
		docs["logs"] = r
	}
	if r := s.Annotations[externalactors.Annotation]; r != "" {
		docs["external_actors"] = r
	}
	if r := s.Annotations[siblings.Annotation]; r != "" {
		docs["siblings"] = r
	}
	if r := s.Annotations[kubestate.AnnotationState]; r != "" {
		docs["k8s_state"] = r
	}
	if r := s.Annotations[activity.Annotation]; r != "" {
		docs["workload_activity"] = r
	}
	if r := s.Annotations[dbstate.AnnotationState]; r != "" {
		docs["db_state"] = r
	}
	if r := s.Annotations[deploc.Annotation]; r != "" { // dep_localization
		docs["dependencies"] = r
	}
	if r := s.Annotations[traces.Annotation]; r != "" {
		docs["traces"] = r
	}
	if r := s.Annotations[peerdiff.Annotation]; r != "" { // only with peer_diff.enabled
		docs["peer_diff"] = r
	}
	return docs
}

// Revise implements Reviser with the model that made the diagnosis (the escalation model's own diagnosis is
// revised by it); the calls come back as cost.
func (f *AIFallback) Revise(ctx context.Context, s contract.Symptom, d contract.Diagnosis, track, refusal string) (*contract.FixSpec, *contract.Mitigation, *contract.Cost, error) {
	dg := f.D
	if f.Escalate != nil && d.Model == f.Escalate.Model.ID() {
		dg = f.Escalate
	}
	n0 := nCalls(dg.Model)
	fix, m, err := dg.Revise(ctx, s, d, track, refusal)
	return fix, m, contract.CostOf(callsSince(dg.Model, n0, "revise")), err
}

// splitCalls: a diagnosis's recorded calls as "diagnose" and "escalate" (by the escalation model's id; the same id
// for both models counts everything as diagnose), the first of each marked as a start.
func splitCalls(all []contract.AICall, primary string, esc *ai.Diagnoser) []contract.AICall {
	var d, e []contract.AICall
	for _, c := range all {
		if esc != nil && c.Model == esc.Model.ID() && c.Model != primary {
			c.Purpose = "escalate"
			e = append(e, c)
			continue
		}
		c.Purpose = "diagnose"
		d = append(d, c)
	}
	return append(markStarts(d), markStarts(e)...)
}

var runFileRe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// keep writes the run to RunsDir (best effort: a failure to keep it never fails the diagnosis).
func (f *AIFallback) keep(s contract.Symptom, run *ai.Run, at time.Time) {
	if f.RunsDir == "" || run == nil {
		return
	}
	b, err := json.MarshalIndent(run, "", " ")
	if err != nil || os.MkdirAll(f.RunsDir, 0o755) != nil {
		return
	}
	name := runFileRe.ReplaceAllString(s.ID, "_") + "-" + at.UTC().Format("20060102T150405.000") + ".json"
	_ = os.WriteFile(filepath.Join(f.RunsDir, name), b, 0o644)
}

// EscalateConfig: `ai.escalate` (design §4.2). The primary model (ai.model) diagnoses first; when its
// outcome matches `when`, the escalation model diagnoses the same symptom and its diagnosis is used.
// Both are re-checked the same way; the accuracy gate keys samples by the model that diagnosed.
//
//	escalate:
//	  model: claude-sonnet-5-5   # pinned id; without command: the claude CLI
//	  cloud_ok: true             # required unless local: incident data goes to a cloud model
//	  max_per_day: 10            # escalations per UTC day (own quota, separate from ai.max_per_day)
//	  budget: 5                  # USD per process (claude CLI reports cost)
//	  when: [no_conclusion, recheck_failed, unknown, low_confidence]
//	  min_confidence: 0.5        # low_confidence threshold
type EscalateConfig struct {
	Model      string   `yaml:"model"`
	Command    []string `yaml:"command,omitempty"`     // like ai.command; empty = the claude CLI
	SystemFlag string   `yaml:"system_flag,omitempty"` // like ai.system_flag
	Timeout    Duration `yaml:"timeout"`
	Budget     float64  `yaml:"budget,omitempty"`
	MaxQueries int      `yaml:"max_queries"` // default 24 (ai.max_queries stays the primary's, default 16)
	MaxTurns   int      `yaml:"max_turns"`   // default: ai.max_turns
	MaxPerDay  int      `yaml:"max_per_day"` // required for a cloud model
	// BudgetPerDay: USD of this model per UTC day across processes (usage.go): a hard cap — an escalation starts
	// only with Reserve left, and the model's process budget is set to what is left. 0 = none.
	BudgetPerDay float64  `yaml:"budget_per_day,omitempty"`
	Reserve      float64  `yaml:"reserve,omitempty"` // default 0.5 USD
	When         []string `yaml:"when"`
	// MinConfidence: low_confidence below this (default 0.5).
	MinConfidence float64 `yaml:"min_confidence,omitempty"`
	// Local: the command runs a model on this host / a host of the same owner (e.g. Ollama). Without it
	// the escalation model is treated as a cloud model. The claude CLI is never local.
	Local bool `yaml:"local,omitempty"`
	// CloudOK: the operator accepts that incident data (alert labels, query results) is sent to a cloud
	// model. Only personal environments set it; company data never goes to cloud models (design §9).
	CloudOK bool `yaml:"cloud_ok,omitempty"`
}

// DefaultEscalateMaxQueries: the escalation model's query cap when none is configured.
const DefaultEscalateMaxQueries = 24

func (a *AIConfig) checkEscalate() error {
	e := a.Escalate
	if e == nil {
		return nil
	}
	if e.Model == "" {
		return fmt.Errorf("ai.escalate.model (pinned model id) is required")
	}
	if e.Model == a.Model && len(e.Command) == 0 && len(a.Command) == 0 {
		return fmt.Errorf("ai.escalate.model is the primary model itself")
	}
	if e.MaxQueries < 0 || e.MaxTurns < 0 || e.MaxPerDay < 0 || e.Budget < 0 {
		return fmt.Errorf("ai.escalate: negative limits")
	}
	if err := (ai.EscalationPolicy{When: e.When, MinConfidence: e.MinConfidence}).Validate(); err != nil {
		return fmt.Errorf("ai.escalate.%w", err)
	}
	if e.Local && len(e.Command) == 0 {
		return fmt.Errorf("ai.escalate.local: the claude CLI (no command) is a cloud model")
	}
	if !e.Local {
		if !e.CloudOK {
			return fmt.Errorf("ai.escalate: model %s is a cloud model: incident data would leave this environment; set cloud_ok: true only for personal environments (company data never goes to cloud models), or local: true for a local command", e.Model)
		}
		if e.MaxPerDay == 0 {
			return fmt.Errorf("ai.escalate.max_per_day: a cloud escalation model needs a daily quota")
		}
	}
	return nil
}

func (e *EscalateConfig) maxQueries() int {
	if e.MaxQueries > 0 {
		return e.MaxQueries
	}
	return DefaultEscalateMaxQueries
}

func (e *EscalateConfig) policy() ai.EscalationPolicy {
	return ai.EscalationPolicy{When: append([]string(nil), e.When...), MinConfidence: e.MinConfidence}
}

// modelConfig: the command of a model section (ai or ai.escalate): the claude CLI with the pinned model,
// or a plain-text command with "--model <id>" and the system prompt flag appended.
func modelConfig(model string, command []string, systemFlag string, timeout Duration, budget float64) ai.ModelConfig {
	cfg := ai.ClaudeConfig(model)
	cfg.Budget = budget
	if len(command) > 0 {
		if systemFlag == "" {
			systemFlag = "--system"
		}
		cfg = ai.ModelConfig{ID: model, Command: append(append([]string(nil), command...), "--model", model), SystemFlag: systemFlag}
	}
	if timeout > 0 {
		cfg.Timeout = time.Duration(timeout)
	}
	return cfg
}

// reconcileDrift: the drift reconciliation of a finished diagnosis (design §6.16), run by the loop before the
// allow-list: an out-of-band change is not a bad deployment; undeclared out-of-band fields are removed explicitly,
// not only re-applied.
func reconcileDrift(d *contract.Diagnosis, sy contract.Symptom) {
	ai.ReconcileDrift(d, sy)
	ai.ResyncRemovals(d, sy)
}
