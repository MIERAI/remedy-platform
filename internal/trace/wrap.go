package trace

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// The wrappers record only inside a diagnosis being traced (FromContext); elsewhere (verification, proposer checks)
// they pass through. Each keeps the optional interfaces of what it wraps, or reproduces the caller's fallback for a
// missing one, so that wrapping changes nothing the caller sees.

// queryHelp / queryExamples: the optional interfaces of a source the AI prompt reads (ai.QueryHelp, ai.QueryExamples).
type queryHelp interface{ QueryLanguage() string }
type queryExamples interface {
	QueryExamples() (query1, query2, claim, expect string)
}

type queryFunc func(ctx context.Context, q port.Query) (port.Result, error)

type src struct {
	name  string
	query queryFunc
}

func (s *src) Name() string { return s.name }
func (s *src) Query(ctx context.Context, q port.Query) (port.Result, error) {
	return s.query(ctx, q)
}

type srcH struct {
	*src
	h queryHelp
}

func (s srcH) QueryLanguage() string { return s.h.QueryLanguage() }

type srcE struct {
	*src
	e queryExamples
}

func (s srcE) QueryExamples() (string, string, string, string) { return s.e.QueryExamples() }

type srcHE struct {
	*src
	h queryHelp
	e queryExamples
}

func (s srcHE) QueryLanguage() string                           { return s.h.QueryLanguage() }
func (s srcHE) QueryExamples() (string, string, string, string) { return s.e.QueryExamples() }

// withHelp: a source answering with q and showing help's optional interfaces (help may be nil).
func withHelp(name string, q queryFunc, help port.Source) port.Source {
	base := &src{name: name, query: q}
	h, hok := help.(queryHelp)
	e, eok := help.(queryExamples)
	switch {
	case hok && eok:
		return srcHE{base, h, e}
	case hok:
		return srcH{base, h}
	case eok:
		return srcE{base, e}
	}
	return base
}

func recordQuery(ctx context.Context, name string, q port.Query, res port.Result, err error) {
	r := FromContext(ctx)
	if r == nil {
		return
	}
	qq := &Query{Source: firstNonEmpty(q.Source, name), Expr: q.Expr, Name: q.Name, At: q.At.UTC(), Text: res.Text, Series: res.Series, Err: errText(err)}
	if q.At.IsZero() {
		qq.At = time.Time{}
	}
	if res.Value != nil {
		v := *res.Value
		qq.Value = &v
	}
	r.add(Event{Kind: KindQuery, Query: qq})
}

// Source: s, recording each query of a traced diagnosis.
func (t *Tracer) Source(s port.Source) port.Source {
	if t == nil || s == nil {
		return s
	}
	return withHelp(s.Name(), func(ctx context.Context, q port.Query) (port.Result, error) {
		res, err := s.Query(ctx, q)
		recordQuery(ctx, s.Name(), q, res, err)
		return res, err
	}, s)
}

type sources struct {
	t     *Tracer
	inner port.Sources
}

func (s sources) Get(name string) (port.Source, bool) {
	src, ok := s.inner.Get(name)
	if !ok || src == nil {
		return src, ok
	}
	return s.t.Source(src), true
}

// Sources: a registry whose sources record (Source).
func (t *Tracer) Sources(s port.Sources) port.Sources {
	if t == nil || s == nil {
		return s
	}
	return sources{t, s}
}

// Model ------------------------------------------------------------------------------------------------------------

type systemCompleter interface {
	CompleteSystem(ctx context.Context, system, prompt string) (string, error)
}
type spender interface{ Spent() float64 }
type budgeter interface{ SetBudget(float64) }
type callLog interface {
	NCalls() int
	CallsSince(n int) []contract.AICall
}

// model: a port.Model that records its calls. It always offers CompleteSystem; an inner model without it gets the
// caller's own fallback (system + "\n\n" + prompt), so the call is the same either way.
type model struct {
	inner port.Model
}

func (m *model) ID() string { return m.inner.ID() }

func (m *model) Complete(ctx context.Context, prompt string) (string, error) {
	out, err := m.inner.Complete(ctx, prompt)
	recordModel(ctx, m.inner.ID(), "", prompt, out, err)
	return out, err
}

func (m *model) CompleteSystem(ctx context.Context, system, prompt string) (string, error) {
	var out string
	var err error
	if sc, ok := m.inner.(systemCompleter); ok {
		out, err = sc.CompleteSystem(ctx, system, prompt)
	} else {
		out, err = m.inner.Complete(ctx, system+"\n\n"+prompt)
	}
	recordModel(ctx, m.inner.ID(), system, prompt, out, err)
	return out, err
}

func (m *model) Spent() float64 {
	if s, ok := m.inner.(spender); ok {
		return s.Spent()
	}
	return 0
}

func (m *model) SetBudget(v float64) {
	if b, ok := m.inner.(budgeter); ok {
		b.SetBudget(v)
	}
}

func (m *model) NCalls() int {
	if l, ok := m.inner.(callLog); ok {
		return l.NCalls()
	}
	return 0
}

func (m *model) CallsSince(n int) []contract.AICall {
	if l, ok := m.inner.(callLog); ok {
		return l.CallsSince(n)
	}
	return nil
}

// Close: the inner model's, when it has one.
func (m *model) Close() error {
	if c, ok := m.inner.(interface{ Close() error }); ok {
		return c.Close()
	}
	return nil
}

func recordModel(ctx context.Context, id, system, prompt, reply string, err error) {
	r := FromContext(ctx)
	if r == nil {
		return
	}
	r.add(Event{Kind: KindModel, Model: &Model{Model: id, PromptSHA: PromptHash(system, prompt), PromptLen: len(system) + len(prompt), Reply: reply, Err: errText(err)}})
}

// Model: m, recording each call of a traced diagnosis (the reply is recorded; the prompt only as a hash).
func (t *Tracer) Model(m port.Model) port.Model {
	if t == nil || m == nil {
		return m
	}
	return &model{inner: m}
}

// Gate --------------------------------------------------------------------------------------------------------------

// GateAPI: the accuracy gate's questions (diagnose.Gate plus the optional ai.ModelGate, ai.MitigationGate,
// ai.ModelMitigationGate).
type GateAPI interface {
	Allow(ctx context.Context, category string, layer contract.Layer, by string) (bool, string, error)
}

type modelGate interface {
	AllowModel(ctx context.Context, category string, layer contract.Layer, by, model string) (bool, string, error)
}
type mitigationGate interface {
	AllowMitigation(ctx context.Context, op string, by string) (bool, string, error)
}
type modelMitigationGate interface {
	AllowMitigationModel(ctx context.Context, op, by, model string) (bool, string, error)
}

// gateAnswer: how a gate (recorded or replayed) answers a normalized question.
type gateAnswer func(ctx context.Context, g Gate) (bool, string, error)

// gate: one type with all four questions; what the inner gate lacks is answered as its caller would do without it.
type gate struct {
	answer gateAnswer
}

func (g gate) ask(ctx context.Context, q Gate) (bool, string, error) {
	ok, why, err := g.answer(ctx, q)
	if r := FromContext(ctx); r != nil {
		q.OK, q.Why, q.Err = ok, why, errText(err)
		r.add(Event{Kind: KindGate, Gate: &q})
	}
	return ok, why, err
}

func (g gate) Allow(ctx context.Context, category string, layer contract.Layer, by string) (bool, string, error) {
	return g.ask(ctx, Gate{Kind: "diagnosis", Category: category, Layer: layer, By: by})
}
func (g gate) AllowModel(ctx context.Context, category string, layer contract.Layer, by, model string) (bool, string, error) {
	return g.ask(ctx, Gate{Kind: "diagnosis", Category: category, Layer: layer, By: by, Model: model})
}
func (g gate) AllowMitigation(ctx context.Context, op, by string) (bool, string, error) {
	return g.ask(ctx, Gate{Kind: "mitigation", Op: op, By: by})
}
func (g gate) AllowMitigationModel(ctx context.Context, op, by, model string) (bool, string, error) {
	return g.ask(ctx, Gate{Kind: "mitigation", Op: op, By: by, Model: model})
}

// liveAnswer: inner's answer to a normalized question, by the same fallbacks its callers use.
func liveAnswer(inner GateAPI) gateAnswer {
	return func(ctx context.Context, q Gate) (bool, string, error) {
		switch q.Kind {
		case "mitigation":
			if mm, ok := inner.(modelMitigationGate); ok && q.Model != "" {
				return mm.AllowMitigationModel(ctx, q.Op, q.By, q.Model)
			}
			if m, ok := inner.(mitigationGate); ok {
				return m.AllowMitigation(ctx, q.Op, q.By)
			}
			return false, i18n.T("aimit.no-gate"), nil // ai.GateMitigation's own answer without one
		default:
			if mg, ok := inner.(modelGate); ok && q.Model != "" {
				return mg.AllowModel(ctx, q.Category, q.Layer, q.By, q.Model)
			}
			return inner.Allow(ctx, q.Category, q.Layer, q.By)
		}
	}
}

// Gate: g, recording each question of a traced diagnosis. nil stays nil (no gate is a decision of its own).
func (t *Tracer) Gate(g GateAPI) GateAPI {
	if t == nil || g == nil {
		return g
	}
	return gate{answer: liveAnswer(g)}
}

// Diagnosers and stages ----------------------------------------------------------------------------------------------

type diagnoser struct {
	name  string
	inner port.Diagnoser
}

func (d diagnoser) Diagnose(ctx context.Context, s contract.Symptom) (contract.Diagnosis, error) {
	unbind := Bind(ctx, s.ID)
	out, err := d.inner.Diagnose(ctx, s)
	unbind()
	if r := FromContext(ctx); r != nil {
		e := &Diagnoser{Name: d.name, Err: errText(err)}
		if err == nil {
			e.Verdict = VerdictOf(out)
		}
		r.add(Event{Kind: KindDiagnoser, Diagnoser: e})
	}
	return out, err
}

// Diagnoser: d, recording its output in a traced diagnosis under name.
func (t *Tracer) Diagnoser(name string, d port.Diagnoser) port.Diagnoser {
	if t == nil || d == nil {
		return d
	}
	return diagnoser{name, d}
}

// StageFunc: a model-free stage (diagnose.FuncStage of the diagnosis pipeline).
type StageFunc = func(contract.Symptom) (contract.Diagnosis, bool)

// Stages: the stages, each recording its verdict under its name. A stage has no context: the recorder is set per
// diagnosis by Bind (stages run inside one Engine.Diagnose, so the engine's diagnoser wrapper binds them).
func (t *Tracer) Stages(names []string, stages []StageFunc) []StageFunc {
	if t == nil || len(stages) == 0 {
		return stages
	}
	out := make([]StageFunc, len(stages))
	for i, st := range stages {
		name := fmt.Sprintf("stage%d", i+1)
		if i < len(names) {
			name = names[i]
		}
		out[i] = func(s contract.Symptom) (contract.Diagnosis, bool) {
			d, ok := st(s)
			if r := recorderOf(s); r != nil {
				e := &Stage{Name: name, OK: ok}
				if ok {
					e.Verdict = VerdictOf(d)
				}
				r.add(Event{Kind: KindStage, Stage: e})
			}
			return d, ok
		}
	}
	return out
}

// Stages take only the symptom: the recorder is found by the symptom id among the diagnoses being traced (Bind).
var (
	bmu   sync.Mutex
	bound = map[string]*Recorder{}
)

func recorderOf(s contract.Symptom) *Recorder {
	bmu.Lock()
	defer bmu.Unlock()
	return bound[s.ID]
}

// Bind: the stages of the diagnosis of symptom id record into ctx's recorder until the returned func is called
// (nested binds of the same diagnosis are no-ops).
func Bind(ctx context.Context, id string) func() {
	r := FromContext(ctx)
	if r == nil {
		return func() {}
	}
	bmu.Lock()
	defer bmu.Unlock()
	if bound[id] == r {
		return func() {}
	}
	bound[id] = r
	return func() {
		bmu.Lock()
		if bound[id] == r {
			delete(bound, id)
		}
		bmu.Unlock()
	}
}

// Context providers -------------------------------------------------------------------------------------------------

type provider struct {
	name  string
	inner port.ContextProvider
}

func (p provider) Enrich(ctx context.Context, s *contract.Symptom) error {
	r := FromContext(ctx)
	if r == nil {
		return p.inner.Enrich(ctx, s)
	}
	before := FlattenSymptom(*s)
	err := p.inner.Enrich(ctx, s)
	set, del := diffFlat(before, FlattenSymptom(*s))
	r.add(Event{Kind: KindContext, Context: &Context{Provider: p.name, Set: set, Del: del, Err: errText(err)}})
	return err
}

// Contexts: the providers, each recording what it changed in a traced diagnosis (named by its type).
func (t *Tracer) Contexts(ps []port.ContextProvider) []port.ContextProvider {
	if t == nil {
		return ps
	}
	out := make([]port.ContextProvider, len(ps))
	for i, p := range ps {
		out[i] = provider{name: ProviderName(p), inner: p}
	}
	return out
}

// ProviderName: a provider's name in a trace (its Go type).
func ProviderName(p port.ContextProvider) string {
	return strings.TrimPrefix(fmt.Sprintf("%T", p), "*")
}

// FlattenSymptom: the symptom's fields a provider may change, as flat keys (kind, summary, target.kind … target.repo,
// target.labels.<k>, labels.<k>, annotations.<k>).
func FlattenSymptom(s contract.Symptom) map[string]string {
	m := map[string]string{
		"id": s.ID, "fingerprint": s.Fingerprint, "kind": s.Kind, "source": s.Source, "summary": s.Summary,
		"target.kind": s.Target.Kind, "target.name": s.Target.Name, "target.namespace": s.Target.Namespace,
		"target.api": s.Target.API, "target.repo": s.Target.Repo,
	}
	for k, v := range s.Target.Labels {
		m["target.labels."+k] = v
	}
	for k, v := range s.Labels {
		m["labels."+k] = v
	}
	for k, v := range s.Annotations {
		m["annotations."+k] = v
	}
	return m
}

func diffFlat(before, after map[string]string) (map[string]string, []string) {
	set := map[string]string{}
	var del []string
	for k, v := range after {
		if b, ok := before[k]; !ok || b != v {
			set[k] = v
		}
	}
	for k := range before {
		if _, ok := after[k]; !ok {
			del = append(del, k)
		}
	}
	sort.Strings(del)
	if len(set) == 0 {
		set = nil
	}
	return set, del
}

// ApplyContext: a recorded provider step applied to s (the replay's context provider).
func ApplyContext(s *contract.Symptom, c Context) {
	for _, k := range c.Del {
		setFlat(s, k, "", true)
	}
	keys := make([]string, 0, len(c.Set))
	for k := range c.Set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		setFlat(s, k, c.Set[k], false)
	}
}

func setMap(m *map[string]string, k, v string, del bool) {
	if del {
		if *m != nil {
			delete(*m, k)
		}
		return
	}
	n := make(map[string]string, len(*m)+1) // symptom maps may be shared with the stored incident: copy
	for kk, vv := range *m {
		n[kk] = vv
	}
	n[k] = v
	*m = n
}

func setFlat(s *contract.Symptom, k, v string, del bool) {
	switch {
	case strings.HasPrefix(k, "target.labels."):
		setMap(&s.Target.Labels, strings.TrimPrefix(k, "target.labels."), v, del)
	case strings.HasPrefix(k, "labels."):
		setMap(&s.Labels, strings.TrimPrefix(k, "labels."), v, del)
	case strings.HasPrefix(k, "annotations."):
		setMap(&s.Annotations, strings.TrimPrefix(k, "annotations."), v, del)
	case k == "id":
		s.ID = v
	case k == "fingerprint":
		s.Fingerprint = v
	case k == "kind":
		s.Kind = v
	case k == "source":
		s.Source = v
	case k == "summary":
		s.Summary = v
	case k == "target.kind":
		s.Target.Kind = v
	case k == "target.name":
		s.Target.Name = v
	case k == "target.namespace":
		s.Target.Namespace = v
	case k == "target.api":
		s.Target.API = v
	case k == "target.repo":
		s.Target.Repo = v
	}
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}
