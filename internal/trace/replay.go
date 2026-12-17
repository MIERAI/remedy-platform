package trace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// ErrNotRecorded: the replay asked for an input the trace does not hold (the cassette's "no match": never a live call).
var ErrNotRecorded = errors.New("trace: not recorded")

// Player: the recorded inputs of one attempt, answering a replay. Each kind of input is consumed in recorded order
// per key; a key asked more often than recorded gets its last answer again. Everything the replay asked for that the
// trace does not hold, or holds differently (a model prompt that changed), is a miss (Misses) — a difference.
type Player struct {
	a Attempt

	mu      sync.Mutex
	queries map[string][]Query
	models  map[string][]Model
	gates   map[string][]Gate
	used    map[string]int
	misses  []string

	// answer: sources whose unrecorded queries the configured source answers (AnswerUnrecorded); pin: the time an
	// unrecorded query without one is asked at. unrecorded / answered: per source, what had no recording, and of
	// that what the configured source answered.
	answer     map[string]bool
	pin        time.Time
	unrecorded map[string]int
	answered   map[string]int
}

// NewPlayer: the inputs of a.
func NewPlayer(a Attempt) *Player {
	p := &Player{a: a, queries: map[string][]Query{}, models: map[string][]Model{}, gates: map[string][]Gate{}, used: map[string]int{},
		answer: map[string]bool{}, unrecorded: map[string]int{}, answered: map[string]int{}}
	for _, e := range a.Events {
		switch {
		case e.Query != nil:
			k := queryKey(e.Query.Source, e.Query.Expr, e.Query.Name, e.Query.At.UTC().Format("2006-01-02T15:04:05.999999999Z"))
			p.queries[k] = append(p.queries[k], *e.Query)
		case e.Model != nil:
			p.models[e.Model.Model] = append(p.models[e.Model.Model], *e.Model)
		case e.Gate != nil:
			k := gateKey(*e.Gate)
			p.gates[k] = append(p.gates[k], *e.Gate)
		}
	}
	return p
}

func queryKey(src, expr, name, at string) string {
	return src + "\x00" + expr + "\x00" + name + "\x00" + at
}

func gateKey(g Gate) string {
	return strings.Join([]string{g.Kind, g.Category, string(g.Layer), g.Op, g.By, g.Model}, "\x00")
}

func (p *Player) miss(s string) {
	p.mu.Lock()
	p.misses = append(p.misses, s)
	p.mu.Unlock()
}

// AnswerUnrecorded: a query to one of these sources that the trace does not hold is asked of the configured source
// instead of failing (a replay whose configuration points the source at a copy of the evidence: a Prometheus on a
// TSDB copy, a kubectl reading a frozen snapshot). A query without a time is asked at pin (the recorded diagnosis
// time): the copy's "now" is not the incident's. Answered queries are no misses; Answered counts them.
func (p *Player) AnswerUnrecorded(sources []string, pin time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, s := range sources {
		if s = strings.TrimSpace(s); s != "" {
			p.answer[s] = true
		}
	}
	p.pin = pin
}

// Unrecorded: per source, the queries the trace did not hold (answered by the configured source or not).
func (p *Player) Unrecorded() map[string]int { return p.counts(p.unrecorded) }

// Answered: per source, the unrecorded queries the configured source answered (AnswerUnrecorded; an error answer
// counts too: it is the copy's answer).
func (p *Player) Answered() map[string]int { return p.counts(p.answered) }

func (p *Player) counts(m map[string]int) map[string]int {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make(map[string]int, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// Misses: what the replay asked for and did not find as recorded.
func (p *Player) Misses() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.misses...)
}

// next: the index of the next answer for key among n recorded ones (the last again when used up).
func (p *Player) next(kind, key string, n int) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	k := kind + "\x01" + key
	i := p.used[k]
	p.used[k] = i + 1
	if i >= n {
		return n - 1
	}
	return i
}

// Query answers a source query from the recording.
func (p *Player) Query(ctx context.Context, source string, q port.Query) (port.Result, error) {
	return p.query(ctx, source, q, nil)
}

// query: from the recording; an unrecorded query to an answered source (AnswerUnrecorded) goes to live, the
// configured source of that name (nil: none).
func (p *Player) query(ctx context.Context, source string, q port.Query, live port.Source) (port.Result, error) {
	src := q.Source
	if src == "" {
		src = source
	}
	at := ""
	if !q.At.IsZero() {
		at = q.At.UTC().Format("2006-01-02T15:04:05.999999999Z")
	} else {
		at = "0001-01-01T00:00:00Z"
	}
	k := queryKey(src, q.Expr, q.Name, at)
	rs := p.queries[k]
	if len(rs) == 0 {
		p.mu.Lock()
		p.unrecorded[src]++
		ask := live != nil && src == source && p.answer[src]
		pin := p.pin
		if ask {
			p.answered[src]++
		}
		p.mu.Unlock()
		if ask {
			lq := q
			if lq.At.IsZero() && !pin.IsZero() {
				lq.At = pin
			}
			return live.Query(ctx, lq)
		}
		p.miss(fmt.Sprintf("query %s %q not recorded", src, short(q.Expr, 120)))
		return port.Result{}, fmt.Errorf("%w: query %s %q", ErrNotRecorded, src, q.Expr)
	}
	r := rs[p.next("q", k, len(rs))]
	if r.Err != "" {
		return port.Result{}, errors.New(r.Err)
	}
	res := port.Result{Text: r.Text, Series: r.Series}
	if r.Value != nil {
		v := *r.Value
		res.Value = &v
	}
	return res, nil
}

// Source: a source named name answering from the recording; help (the configured source) gives the optional
// query-language interfaces the AI prompt reads, so the replayed prompt is the recorded one. help is queried only for
// what the trace does not hold, and only when name is answered (AnswerUnrecorded).
func (p *Player) Source(name string, help port.Source) port.Source {
	return withHelp(name, func(ctx context.Context, q port.Query) (port.Result, error) {
		return p.query(ctx, name, q, help)
	}, help)
}

type playerSources struct {
	p     *Player
	inner port.Sources
}

func (s playerSources) Get(name string) (port.Source, bool) {
	var help port.Source
	ok := false
	if s.inner != nil {
		help, ok = s.inner.Get(name)
	}
	if !ok {
		// a source the replay's configuration does not have: answer only if the trace has it
		found := false
		for _, rs := range s.p.queries {
			if len(rs) > 0 && rs[0].Source == name {
				found = true
				break
			}
		}
		if !found {
			return nil, false
		}
	}
	return s.p.Source(name, help), true
}

// Sources: the registry inner (configured, never queried) answering from the recording.
func (p *Player) Sources(inner port.Sources) port.Sources { return playerSources{p, inner} }

// replayModel answers model calls from the recording, in recorded order per model id.
type replayModel struct {
	p  *Player
	id string
}

func (m *replayModel) ID() string { return m.id }

func (m *replayModel) Complete(ctx context.Context, prompt string) (string, error) {
	return m.CompleteSystem(ctx, "", prompt)
}

func (m *replayModel) CompleteSystem(_ context.Context, system, prompt string) (string, error) {
	rs := m.p.models[m.id]
	if len(rs) == 0 {
		m.p.miss(fmt.Sprintf("model %s: no recorded reply", m.id))
		return "", fmt.Errorf("%w: model %s", ErrNotRecorded, m.id)
	}
	m.p.mu.Lock()
	i := m.p.used["m\x01"+m.id]
	m.p.used["m\x01"+m.id] = i + 1
	m.p.mu.Unlock()
	if i >= len(rs) {
		m.p.miss(fmt.Sprintf("model %s: call %d not recorded (%d recorded)", m.id, i+1, len(rs)))
		return "", fmt.Errorf("%w: model %s call %d", ErrNotRecorded, m.id, i+1)
	}
	r := rs[i]
	if h := PromptHash(system, prompt); h != r.PromptSHA {
		m.p.miss(fmt.Sprintf("model %s call %d: the prompt changed (%d → %d bytes); the recorded reply was given", m.id, i+1, r.PromptLen, len(system)+len(prompt)))
	}
	if r.Err != "" {
		return "", errors.New(r.Err)
	}
	return r.Reply, nil
}

// Model: a model with id answering from the recording (never a live call).
func (p *Player) Model(id string) port.Model { return &replayModel{p: p, id: id} }

// Gate: the accuracy gate answering from the recording.
func (p *Player) Gate() GateAPI {
	return gate{answer: func(_ context.Context, q Gate) (bool, string, error) {
		k := gateKey(q)
		rs := p.gates[k]
		if len(rs) == 0 {
			p.miss(fmt.Sprintf("gate %s %s%s not recorded", q.Kind, q.Category, q.Op))
			return false, "", fmt.Errorf("%w: gate %s %s%s", ErrNotRecorded, q.Kind, q.Category, q.Op)
		}
		r := rs[p.next("g", k, len(rs))]
		if r.Err != "" {
			return r.OK, r.Why, errors.New(r.Err)
		}
		return r.OK, r.Why, nil
	}}
}

type replayProvider struct {
	name string
	c    Context
}

func (r replayProvider) Enrich(_ context.Context, s *contract.Symptom) error {
	ApplyContext(s, r.c)
	if r.c.Err != "" {
		return errors.New(r.c.Err)
	}
	return nil
}

// Contexts: one provider per recorded context step, applying what the live provider changed.
func (p *Player) Contexts() []port.ContextProvider {
	var out []port.ContextProvider
	for _, e := range p.a.Of(KindContext) {
		out = append(out, replayProvider{name: e.Context.Provider, c: *e.Context})
	}
	return out
}

// Diff: one difference between a recorded and a replayed attempt.
type Diff struct {
	Where    string // decision / diagnoser engine / stage deploc / miss …
	Field    string
	Recorded string
	Replayed string
}

func (d Diff) String() string {
	if d.Field == "" {
		return d.Where + ": " + d.Replayed
	}
	return fmt.Sprintf("%s %s: recorded %s, replayed %s", d.Where, d.Field, orDash(d.Recorded), orDash(d.Replayed))
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// Compare: the outputs of the replayed attempt (its events, as a Sink received them) against the recorded one —
// every stage and diagnoser output in order, the decision (state, conclusion, fix, mitigation, reason, outcome) —
// plus the replay's misses.
func Compare(rec Attempt, rep []Event, misses []string) []Diff {
	var out []Diff
	key := func(e Event) (string, any) {
		switch {
		case e.Stage != nil:
			return "stage " + e.Stage.Name, e.Stage
		case e.Diagnoser != nil:
			return "diagnoser " + e.Diagnoser.Name, e.Diagnoser
		}
		return "", nil
	}
	pick := func(evs []Event) ([]string, []any) {
		var ks []string
		var vs []any
		for _, e := range evs {
			if k, v := key(e); k != "" {
				ks, vs = append(ks, k), append(vs, v)
			}
		}
		return ks, vs
	}
	rk, rv := pick(rec.Events)
	pk, pv := pick(rep)
	for i := 0; i < len(rk) || i < len(pk); i++ {
		switch {
		case i >= len(pk):
			out = append(out, Diff{Where: rk[i], Field: "output", Recorded: "present", Replayed: "not run"})
		case i >= len(rk):
			out = append(out, Diff{Where: pk[i], Field: "output", Recorded: "not run", Replayed: "present"})
		case rk[i] != pk[i]:
			out = append(out, Diff{Where: fmt.Sprintf("step %d", i+1), Field: "", Recorded: rk[i], Replayed: pk[i] + " (recorded " + rk[i] + ")"})
		default:
			out = append(out, diffJSON(rk[i], rv[i], pv[i])...)
		}
	}
	var dec *Decision
	for _, e := range rep {
		if e.Decision != nil {
			dec = e.Decision
		}
	}
	rd := rec.Decision()
	switch {
	case rd == nil && dec == nil:
	case rd == nil:
		out = append(out, Diff{Where: "decision", Field: "state", Recorded: "", Replayed: dec.State})
	case dec == nil:
		out = append(out, Diff{Where: "decision", Field: "state", Recorded: rd.State, Replayed: ""})
	default:
		out = append(out, diffJSON("decision", rd, dec)...)
	}
	for _, m := range misses {
		out = append(out, Diff{Where: "miss", Replayed: m})
	}
	return out
}

// AddedLater: informational fields added to the recorded outputs after traces were already being written (the last
// path segment): a replay leaf that the recording lacks is not a difference, so older corpora stay comparable. Once
// recorded, they compare like any other leaf. entry: the knowledge entry of a verdict (contract 1.3).
var AddedLater = map[string]bool{"entry": true}

func addedLater(path string) bool {
	if i := strings.LastIndexByte(path, '.'); i >= 0 {
		path = path[i+1:]
	}
	return AddedLater[path]
}

// diffJSON: the leaves of a and b (as JSON) that differ, by path.
func diffJSON(where string, a, b any) []Diff {
	fa, fb := map[string]string{}, map[string]string{}
	flattenJSON("", toAny(a), fa)
	flattenJSON("", toAny(b), fb)
	keys := map[string]bool{}
	for k := range fa {
		keys[k] = true
	}
	for k := range fb {
		keys[k] = true
	}
	var ks []string
	for k := range keys {
		if _, recorded := fa[k]; !recorded && addedLater(k) {
			continue // a field the recording predates: not a difference (an empty one is omitted, so "both" compare)
		}
		if fa[k] != fb[k] {
			ks = append(ks, k)
		}
	}
	sort.Strings(ks)
	var out []Diff
	for _, k := range ks {
		out = append(out, Diff{Where: where, Field: k, Recorded: short(fa[k], 160), Replayed: short(fb[k], 160)})
	}
	return out
}

func toAny(v any) any {
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}

func flattenJSON(prefix string, v any, out map[string]string) {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			p := k
			if prefix != "" {
				p = prefix + "." + k
			}
			flattenJSON(p, e, out)
		}
	case []any:
		for i, e := range x {
			flattenJSON(fmt.Sprintf("%s[%d]", prefix, i), e, out)
		}
	case nil:
	default:
		b, _ := json.Marshal(x)
		out[prefix] = string(b)
	}
}

func short(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
