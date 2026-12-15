// Package trace: the incident trace (design §6.27, architecture v2 step A0). Everything one incident's handling
// consumed and produced, recorded at the loop's existing boundaries, so that the handling can be replayed offline —
// no cluster, no Prometheus, no model — and give the same diagnosis and decision:
//
//	begin      the incident as handed to diagnosis (state, earlier fixes), the moment, the mode
//	context    one context provider: what it changed in the symptom (labels, documents in annotations), its error
//	query      one source query of a diagnosis (rules, AI) and its result or error
//	model      one model call: the model, a hash of the prompt (never the prompt), the reply or error
//	gate       one accuracy-gate question (the ledger's answer is history, so it is an input)
//	stage      one model-free stage (differential trees, peer diff, dependency localization): its verdict or abstention
//	diagnoser  the output of a diagnoser (the engine as a whole, the AI fallback)
//	decision   what the loop made of it: the final diagnosis after the platform's own checks, the state, the outcome
//	propose    the proposer's input and output (PR mode; recorded, not re-run: it lands changes through a plugin and a forge)
//	fault      a supervised plugin call that panicked or ran past its timeout (internal/supervise; never compared)
//	escalation an action the repeat-fix limit stopped / an incident handed over at the restart intensity (never compared)
//	step       one diagnosis stage as the kernel's pipeline ran it: concluded / abstained / fault / error, and why
//	           (internal/pipeline; never compared: the stage and diagnoser events carry the outputs)
//
// The format is one JSON object per line (remedy-trace/v1), one append-only file per incident; each handling of the
// incident (a re-diagnosis after a failed fix is a new one) is an attempt, written in one append when it ends. The
// record is borrowed from VCR-style cassettes (recorded answers, an explicit "not recorded" error instead of a live
// call, a matcher that ignores per-run noise such as the AI prompt's nonce) and event sourcing (versioned,
// append-only events; the replay re-derives the outputs from the inputs).
//
// Secret values are never written: every string of an event goes through the regression fixtures' redaction
// (regress.RedactText) before it is written; an event where something was hidden carries redacted: true (its replay
// may differ: the replay sees what was written). Prompts are hashed, never stored.
//
// Off (no tracer) nothing is wrapped: every method of a nil *Tracer returns its argument unchanged.
package trace

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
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

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/regress"
)

// Schema: the trace format. A reader refuses lines of another schema.
const Schema = "remedy-trace/v1"

// Event kinds.
const (
	KindBegin     = "begin"
	KindContext   = "context"
	KindQuery     = "query"
	KindModel     = "model"
	KindGate      = "gate"
	KindStage     = "stage"
	KindDiagnoser = "diagnoser"
	KindDecision  = "decision"
	KindPropose   = "propose"
	KindFault     = "fault"
	KindStep      = "step"
	KindEscalate  = "escalation"
	// KindShadow: a model-free conclusion of a shadow knowledge entry, recorded instead of concluding (design §7.6).
	KindShadow = "shadow"
	// KindMiss: replay only — an input the replay asked for that the trace does not hold (or holds differently).
	KindMiss = "miss"
)

// Event: one line.
type Event struct {
	Schema   string    `json:"schema"`
	Kind     string    `json:"kind"`
	Incident string    `json:"incident"`
	Attempt  int       `json:"attempt"`
	Seq      int       `json:"seq"`
	At       time.Time `json:"at"` // wall clock when recorded (never compared)
	Redacted bool      `json:"redacted,omitempty"`

	Begin     *Begin      `json:"begin,omitempty"`
	Context   *Context    `json:"context,omitempty"`
	Query     *Query      `json:"query,omitempty"`
	Model     *Model      `json:"model,omitempty"`
	Gate      *Gate       `json:"gate,omitempty"`
	Stage     *Stage      `json:"stage,omitempty"`
	Diagnoser *Diagnoser  `json:"diagnoser,omitempty"`
	Decision  *Decision   `json:"decision,omitempty"`
	Propose   *Propose    `json:"propose,omitempty"`
	Fault     *Fault      `json:"fault,omitempty"`
	Step      *Step       `json:"step,omitempty"`
	Escalate  *Escalation `json:"escalation,omitempty"`
	Shadow    *Shadow     `json:"shadow,omitempty"`
	Miss      string      `json:"miss,omitempty"`
}

// Begin: the incident as handed to diagnosis and the moment (the loop's clock: the evaluation time annotation is
// derived from it).
type Begin struct {
	Incident   port.Incident `json:"incident"`
	Now        time.Time     `json:"now"`
	ReportOnly bool          `json:"report_only,omitempty"`
	Config     string        `json:"config,omitempty"` // hash of the configuration in force (informational)
}

// Context: what one provider changed in the symptom. Keys are flattened (FlattenSymptom); Del lists map keys removed.
type Context struct {
	Provider string            `json:"provider"`
	Set      map[string]string `json:"set,omitempty"`
	Del      []string          `json:"del,omitempty"`
	Err      string            `json:"err,omitempty"`
}

// Query: one source query and its answer.
type Query struct {
	Source string    `json:"source"`
	Expr   string    `json:"expr"`
	Name   string    `json:"name,omitempty"`
	At     time.Time `json:"at,omitzero"`
	Value  *float64  `json:"value,omitempty"`
	Text   string    `json:"text,omitempty"`
	Series int       `json:"series,omitempty"`
	Err    string    `json:"err,omitempty"`
}

// Model: one model call.
type Model struct {
	Model     string `json:"model"`
	PromptSHA string `json:"prompt_sha256"` // over system + prompt, the per-run nonce normalized (PromptHash)
	PromptLen int    `json:"prompt_len"`
	Reply     string `json:"reply,omitempty"`
	Err       string `json:"err,omitempty"`
}

// Gate: one accuracy-gate question and its answer. Kind diagnosis: Category / Layer; kind mitigation: Op.
type Gate struct {
	Kind     string         `json:"kind"` // diagnosis | mitigation
	Category string         `json:"category,omitempty"`
	Layer    contract.Layer `json:"layer,omitempty"`
	Op       string         `json:"op,omitempty"`
	By       string         `json:"by,omitempty"`
	Model    string         `json:"model,omitempty"`
	OK       bool           `json:"ok"`
	Why      string         `json:"why,omitempty"`
	Err      string         `json:"err,omitempty"`
}

// Stage: one model-free stage: its verdict, or OK false (abstained).
type Stage struct {
	Name    string   `json:"name"`
	OK      bool     `json:"ok"`
	Verdict *Verdict `json:"verdict,omitempty"`
}

// Diagnoser: one diagnoser's output.
type Diagnoser struct {
	Name    string   `json:"name"`
	Verdict *Verdict `json:"verdict,omitempty"`
	Err     string   `json:"err,omitempty"`
}

// Verdict: the comparable part of a diagnosis (no ids, times, costs or evidence timestamps).
type Verdict struct {
	By         string               `json:"by,omitempty"`
	Rule       string               `json:"rule,omitempty"`
	Entry      string               `json:"entry,omitempty"` // the knowledge entry "<id>@<version>" (contract 1.3)
	Model      string               `json:"model,omitempty"`
	Conclusion *contract.Conclusion `json:"conclusion,omitempty"`
	Fix        *contract.FixSpec    `json:"fix,omitempty"`
	Mitigation *contract.Mitigation `json:"mitigation,omitempty"`
	Target     *contract.Target     `json:"target,omitempty"`
	ReportOnly bool                 `json:"report_only,omitempty"`
	Reason     string               `json:"reason,omitempty"`
}

// VerdictOf: the comparable part of d.
func VerdictOf(d contract.Diagnosis) *Verdict {
	return &Verdict{By: d.By, Rule: d.Rule, Entry: d.Entry, Model: d.Model, Conclusion: d.Conclusion, Fix: d.Fix, Mitigation: d.Mitigation,
		Target: d.Target, ReportOnly: d.ReportOnly, Reason: d.Reason}
}

// Decision: what the loop made of the diagnosis.
type Decision struct {
	State       string   `json:"state"`
	Verdict     *Verdict `json:"verdict,omitempty"`
	Outcome     string   `json:"outcome,omitempty"`
	OutcomeNote string   `json:"outcome_note,omitempty"`
}

// Propose: the proposer's input (the diagnosis handed to it) and its output.
type Propose struct {
	Input      *Verdict `json:"input,omitempty"`
	Proposal   string   `json:"proposal,omitempty"`
	Track      string   `json:"track,omitempty"`
	Change     string   `json:"change,omitempty"` // <plugin>/<op>
	PR         string   `json:"pr,omitempty"`
	Held       string   `json:"held,omitempty"`
	ReportOnly string   `json:"report_only,omitempty"`
	Err        string   `json:"err,omitempty"`
}

// Escalation: an action the repeat-fix limit stopped, or an incident handed to a human at the restart intensity
// (kind repeat | intensity; to mitigation | human). Never compared: its effect is in the decision.
type Escalation struct {
	Kind   string `json:"kind"`
	Action string `json:"action,omitempty"`
	Track  string `json:"track,omitempty"`
	Count  int    `json:"count"`
	To     string `json:"to"`
}

// Step: one diagnosis stage as the kernel's pipeline ran it (internal/pipeline).
type Step struct {
	Name    string   `json:"name"`
	Outcome string   `json:"outcome"` // concluded | abstained | fault | error
	Reasons []string `json:"reasons,omitempty"`
}

// Shadow: the conclusion a stage would have given under a shadow knowledge entry (knowledge.shadow, design §7.6): the
// stage abstained instead. Never compared by replay; counted by the knowledge statistics.
type Shadow struct {
	Stage   string   `json:"stage"`
	Entry   string   `json:"entry"` // "<id>@<version>"
	Verdict *Verdict `json:"verdict"`
}

// Shadow records one shadow conclusion (nil recorder: nothing).
func (r *Recorder) Shadow(s Shadow) { r.add(Event{Kind: KindShadow, Shadow: &s}) }

// Fault: a supervised plugin call that did not return (internal/supervise): kind and name of the call, cause panic |
// timeout, and the (redacted) panic value or the bound.
type Fault struct {
	Kind  string `json:"kind"`
	Name  string `json:"name,omitempty"`
	Cause string `json:"cause"`
	Msg   string `json:"msg,omitempty"`
}

// Fault records a supervised call's fault in the attempt (nil recorder: nothing).
func (r *Recorder) Fault(f Fault) { r.add(Event{Kind: KindFault, Fault: &f}) }

// Escalation: records one escalation (nil recorder: nothing).
func (r *Recorder) Escalation(e Escalation) { r.add(Event{Kind: KindEscalate, Escalate: &e}) }

// Step: records one pipeline step (nil recorder: nothing).
func (r *Recorder) Step(s Step) { r.add(Event{Kind: KindStep, Step: &s}) }

// Tracer: where traces go. Dir: one <incident>.jsonl per incident. Sink (tests, replay): events go there instead of a
// file. A nil *Tracer is off.
type Tracer struct {
	Dir    string
	Config string // hash of the configuration (Begin.Config)
	Sink   func(Event)
	Now    func() time.Time

	mu sync.Mutex
}

func (t *Tracer) now() time.Time {
	if t.Now != nil {
		return t.Now().UTC()
	}
	return time.Now().UTC()
}

// Recorder: one attempt being recorded (in the context of its diagnosis).
type Recorder struct {
	t        *Tracer
	incident string
	attempt  int
	mu       sync.Mutex
	events   []Event
	done     bool
}

type recKey struct{}

// FromContext: the recorder of the diagnosis ctx belongs to (nil = not recording).
func FromContext(ctx context.Context) *Recorder {
	r, _ := ctx.Value(recKey{}).(*Recorder)
	return r
}

// Begin starts recording one attempt of inc's handling; End writes it.
func (t *Tracer) Begin(ctx context.Context, inc port.Incident, now time.Time, reportOnly bool) (context.Context, *Recorder) {
	if t == nil {
		return ctx, nil
	}
	r := &Recorder{t: t, incident: inc.ID, attempt: t.nextAttempt(inc.ID)}
	r.add(Event{Kind: KindBegin, Begin: &Begin{Incident: inc, Now: now.UTC(), ReportOnly: reportOnly, Config: t.Config}})
	return context.WithValue(ctx, recKey{}, r), r
}

func (r *Recorder) add(e Event) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.done {
		return
	}
	e.Incident, e.Attempt, e.Seq, e.At = r.incident, r.attempt, len(r.events), r.t.now()
	r.events = append(r.events, e)
}

// End records the decision and writes the attempt (one append).
func (r *Recorder) End(d Decision) error {
	if r == nil {
		return nil
	}
	r.add(Event{Kind: KindDecision, Decision: &d})
	r.mu.Lock()
	r.done = true
	evs := r.events
	r.mu.Unlock()
	return r.t.write(r.incident, evs)
}

// Record writes one event outside a diagnosis (propose) for incident; it joins the incident's last attempt.
func (t *Tracer) Record(incident string, e Event) error {
	if t == nil {
		return nil
	}
	n := t.nextAttempt(incident) - 1
	e.Incident, e.Attempt, e.Seq, e.At = incident, n, -1, t.now()
	return t.write(incident, []Event{e})
}

var idSafe = regexp.MustCompile(`[^A-Za-z0-9._-]`)

// Path: the trace file of an incident.
func (t *Tracer) Path(incident string) string {
	return filepath.Join(t.Dir, idSafe.ReplaceAllString(incident, "_")+".jsonl")
}

// nextAttempt: 1 + the attempts already in the incident's trace.
func (t *Tracer) nextAttempt(incident string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.Sink != nil || t.Dir == "" {
		return 1
	}
	evs, err := ReadFile(t.Path(incident))
	if err != nil {
		return 1
	}
	n := 0
	for _, e := range evs {
		if e.Kind == KindBegin && e.Attempt > n {
			n = e.Attempt
		}
	}
	return n + 1
}

func (t *Tracer) write(incident string, evs []Event) error {
	lines := make([][]byte, 0, len(evs))
	for _, e := range evs {
		e.Schema = Schema
		b, red, err := redactEvent(e)
		if err != nil {
			return err
		}
		if red {
			e.Redacted = true
			if b, _, err = redactEvent(e); err != nil {
				return err
			}
		}
		if t.Sink != nil {
			var out Event
			if err := json.Unmarshal(b, &out); err != nil {
				return err
			}
			t.Sink(out)
			continue
		}
		lines = append(lines, b)
	}
	if t.Sink != nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := os.MkdirAll(t.Dir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(t.Path(incident), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	var buf []byte
	for _, l := range lines {
		buf = append(append(buf, l...), '\n')
	}
	_, err = f.Write(buf)
	return errors.Join(err, f.Close())
}

// redactEvent: e as JSON with every string value redacted; true = something was hidden.
func redactEvent(e Event) ([]byte, bool, error) {
	raw, err := json.Marshal(e)
	if err != nil {
		return nil, false, err
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, false, err
	}
	changed := false
	v = redactValue(v, &changed)
	b, err := json.Marshal(v)
	return b, changed, err
}

func redactValue(v any, changed *bool) any {
	switch x := v.(type) {
	case string:
		r := redactText(x)
		if r != x {
			*changed = true
		}
		return r
	case []any:
		for i := range x {
			x[i] = redactValue(x[i], changed)
		}
		return x
	case map[string]any:
		for k, e := range x {
			x[k] = redactValue(e, changed)
		}
		return x
	}
	return v
}

const secretWords = `PASSWORD|PASSWD|SECRET|TOKEN|API_?KEY|ACCESS_?KEY|PRIVATE_?KEY|CREDENTIAL|AUTH_?KEY`

var (
	// JSON forms the fixtures' (YAML / text) redaction does not see: a model reply or a compact-JSON query result.
	// "password": "x"   /   {"name": "DB_PASSWORD", "value": "x"}
	jsonKeyRe = regexp.MustCompile(`(?i)("[A-Za-z0-9_.-]*(?:` + secretWords + `)[A-Za-z0-9_.-]*"\s*:\s*)"(?:[^"\\]|\\.)*"`)
	jsonEnvRe = regexp.MustCompile(`(?i)("name"\s*:\s*"[A-Za-z0-9_]*(?:` + secretWords + `)[A-Za-z0-9_]*"\s*,\s*"value"\s*:\s*)"(?:[^"\\]|\\.)*"`)
)

// redactText: the regression fixtures' redaction (regress.RedactText) plus its JSON forms.
func redactText(s string) string {
	s = regress.RedactText(s)
	s = jsonEnvRe.ReplaceAllString(s, `${1}"`+regress.Redacted+`"`)
	return jsonKeyRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := jsonKeyRe.FindStringSubmatch(m)
		if strings.HasSuffix(m, `"`+regress.Redacted+`"`) {
			return m
		}
		return sub[1] + `"` + regress.Redacted + `"`
	})
}

// RedactVerdict: v as it would be written (for comparing a replayed verdict with a recorded one).
func RedactVerdict(v *Verdict) *Verdict {
	if v == nil {
		return nil
	}
	b, _, err := redactEvent(Event{Diagnoser: &Diagnoser{Verdict: v}})
	if err != nil {
		return v
	}
	var e Event
	if json.Unmarshal(b, &e) != nil || e.Diagnoser == nil {
		return v
	}
	return e.Diagnoser.Verdict
}

// ReadFile: every event of one trace file, in file order. A line of another schema is an error.
func ReadFile(p string) ([]Event, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []Event
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 64<<20)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var e Event
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			return nil, fmt.Errorf("%s:%d: %w", p, n, err)
		}
		if e.Schema != Schema {
			return nil, fmt.Errorf("%s:%d: schema %q (want %s)", p, n, e.Schema, Schema)
		}
		out = append(out, e)
	}
	return out, sc.Err()
}

// Attempt: one recorded handling: its begin, the events in between, its decision, and the propose records after it.
type Attempt struct {
	Incident string
	N        int
	Events   []Event
}

// Begin event of the attempt (nil = incomplete).
func (a Attempt) Begin() *Begin {
	for _, e := range a.Events {
		if e.Kind == KindBegin {
			return e.Begin
		}
	}
	return nil
}

// Decision event of the attempt (nil = the attempt was not finished).
func (a Attempt) Decision() *Decision {
	for _, e := range a.Events {
		if e.Kind == KindDecision {
			return e.Decision
		}
	}
	return nil
}

// Of: the events of one kind, in order.
func (a Attempt) Of(kind string) []Event {
	var out []Event
	for _, e := range a.Events {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}

// Attempts groups events by incident and attempt (sorted).
func Attempts(evs []Event) []Attempt {
	idx := map[[2]string]*Attempt{}
	var keys [][2]string
	for _, e := range evs {
		k := [2]string{e.Incident, fmt.Sprintf("%09d", e.Attempt)}
		a := idx[k]
		if a == nil {
			a = &Attempt{Incident: e.Incident, N: e.Attempt}
			idx[k] = a
			keys = append(keys, k)
		}
		a.Events = append(a.Events, e)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i][0] != keys[j][0] {
			return keys[i][0] < keys[j][0]
		}
		return keys[i][1] < keys[j][1]
	})
	out := make([]Attempt, 0, len(keys))
	for _, k := range keys {
		out = append(out, *idx[k])
	}
	return out
}

// Load: the attempts of a trace file, or of every *.jsonl of a directory.
func Load(path string) ([]Attempt, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	files := []string{path}
	if st.IsDir() {
		if files, err = filepath.Glob(filepath.Join(path, "*.jsonl")); err != nil {
			return nil, err
		}
		sort.Strings(files)
	}
	var all []Event
	for _, f := range files {
		evs, err := ReadFile(f)
		if err != nil {
			return nil, err
		}
		all = append(all, evs...)
	}
	return Attempts(all), nil
}

var nonceRe = regexp.MustCompile(`<<<(END )?DATA [0-9a-f]{16} `)

// PromptHash: sha256 of system + prompt with the AI prompt's per-run nonce normalized (otherwise no two runs match).
func PromptHash(system, prompt string) string {
	h := sha256.New()
	h.Write([]byte(nonceRe.ReplaceAllString(system, "<<<${1}DATA * ")))
	h.Write([]byte{0})
	h.Write([]byte(nonceRe.ReplaceAllString(prompt, "<<<${1}DATA * ")))
	return hex.EncodeToString(h.Sum(nil))
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
