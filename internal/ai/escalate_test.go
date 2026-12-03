package ai

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// namedModel: a scripted model with its own id (primary vs escalation).
type namedModel struct {
	*fakeModel
	id   string
	cost float64 // per call, through Spent
	err  error
}

func (m *namedModel) ID() string { return m.id }
func (m *namedModel) Complete(ctx context.Context, p string) (string, error) {
	if m.err != nil {
		m.prompts = append(m.prompts, p)
		return "", m.err
	}
	return m.fakeModel.Complete(ctx, p)
}
func (m *namedModel) Spent() float64 { return m.cost * float64(len(m.prompts)) }

const giveUp = `{"action":"give_up","reason":"cannot tell"}`

// a conclusion whose claim does not hold, then (revision) a holding one
const concludeWrongThenLeak = `{"action":"conclude","hypotheses":[{"statement":"wrong","claims":[{"source":"bundle","expr":"k8s:last_reason","expect":"== Completed"}]}],
 "conclusion":{"hypothesis":0,"cause":"x","category":"graceful_termination_not_incident","confidence":0.9}}`

const concludeUnknown = `{"action":"conclude","hypotheses":[{"statement":"it was killed","claims":[{"source":"bundle","expr":"k8s:last_reason","expect":"== OOMKilled"}]}],
 "conclusion":{"hypothesis":0,"cause":"not sure why","category":"unknown","confidence":0.3}}`

func escalator(t *testing.T, primary, esc *namedModel) (*Escalator, contract.Symptom) {
	t.Helper()
	p, s := newDiag(t, "INC-1999.json", primary)
	e, _ := newDiag(t, "INC-1999.json", esc)
	e.MaxQueries = 24
	return &Escalator{Primary: p, PrimaryModel: primary.id, Escalate: e,
		Policy: EscalationPolicy{When: []string{WhenNoConclusion, WhenRecheckFailed, WhenUnknown, WhenLowConfidence}}}, s
}

func TestEscalateWhenPrimaryGivesUp(t *testing.T) {
	primary := &namedModel{fakeModel: scripted(giveUp), id: "qwen"}
	esc := &namedModel{fakeModel: scripted(concludeLeak), id: "sonnet", cost: 0.2}
	e, s := escalator(t, primary, esc)
	r, err := e.Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	d := r.Diagnosis
	if d.Model != "sonnet" || d.By != "ai" || d.Conclusion == nil || d.Conclusion.Category != "memory_leak" {
		t.Fatalf("diagnosis %+v", d)
	}
	x := r.Escalation
	if x == nil || x.Trigger != WhenNoConclusion || x.From != "qwen" || x.To != "sonnet" || x.Skipped != "" || x.Primary == nil {
		t.Fatalf("escalation %+v", x)
	}
	if x.Primary.Diagnosis.Model != "qwen" || x.Primary.Diagnosis.Conclusion != nil || !strings.Contains(x.Reason, "cannot tell") {
		t.Fatalf("primary %+v / %s", x.Primary.Diagnosis, x.Reason)
	}
	if r.CostUSD != 0.2 || x.CostUSD != 0.2 {
		t.Fatalf("cost %v / %v", r.CostUSD, x.CostUSD)
	}
	// the escalation model has its own query cap in its prompt
	if !strings.Contains(esc.prompts[0], "queries used 0 of 24") {
		t.Errorf("escalation prompt without its own cap:\n%s", esc.prompts[0][len(esc.prompts[0])-200:])
	}
}

func TestEscalateWhenRecheckFailed(t *testing.T) {
	// the primary concludes, fails the re-check, revises and is accepted: still escalated (recheck_failed)
	primary := &namedModel{fakeModel: scripted(concludeWrongThenLeak, concludeLeak), id: "qwen"}
	esc := &namedModel{fakeModel: scripted(concludeLeak), id: "sonnet"}
	e, s := escalator(t, primary, esc)
	r, err := e.Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if r.Escalation == nil || r.Escalation.Trigger != WhenRecheckFailed || r.Diagnosis.Model != "sonnet" {
		t.Fatalf("%+v", r.Escalation)
	}
	if c := r.Escalation.Primary.Diagnosis.Conclusion; c == nil || c.Category != "memory_leak" {
		t.Fatalf("primary conclusion %+v", c)
	}
}

func TestEscalateUnknownAndLowConfidence(t *testing.T) {
	for _, tc := range []struct {
		when  []string
		reply string
		want  string
	}{
		{[]string{WhenUnknown}, concludeUnknown, WhenUnknown},
		{[]string{WhenLowConfidence}, concludeUnknown, WhenLowConfidence},
		{[]string{WhenLowConfidence}, strings.Replace(concludeLeak, `"confidence":0.8`, `"confidence":0.4`, 1), WhenLowConfidence},
		{[]string{WhenNoConclusion}, concludeUnknown, ""}, // a conclusion, even unknown, is not "no conclusion"
		{[]string{WhenUnknown, WhenLowConfidence}, concludeLeak, ""},
	} {
		primary := &namedModel{fakeModel: scripted(tc.reply), id: "qwen"}
		esc := &namedModel{fakeModel: scripted(concludeLeak), id: "sonnet"}
		e, s := escalator(t, primary, esc)
		e.Policy.When = tc.when
		r, err := e.Run(context.Background(), s)
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		if r.Escalation != nil {
			got = r.Escalation.Trigger
		}
		if got != tc.want {
			t.Errorf("when %v, reply %.60s: trigger %q, want %q", tc.when, tc.reply, got, tc.want)
		}
		if tc.want == "" && (len(esc.prompts) != 0 || r.Diagnosis.Model != "qwen") {
			t.Errorf("when %v: escalation model ran although the primary concluded", tc.when)
		}
	}
}

func TestNoEscalationWhenPrimaryConcludes(t *testing.T) {
	primary := &namedModel{fakeModel: scripted(concludeLeak), id: "qwen"}
	esc := &namedModel{fakeModel: scripted(concludeLeak), id: "sonnet"}
	e, s := escalator(t, primary, esc)
	r, err := e.Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if r.Escalation != nil || r.Diagnosis.Model != "qwen" || len(esc.prompts) != 0 {
		t.Fatalf("escalated: %+v", r.Escalation)
	}
}

func TestEscalationSkipped(t *testing.T) {
	// quota: the primary's diagnosis stands, the report says why the escalation did not run
	primary := &namedModel{fakeModel: scripted(giveUp), id: "qwen"}
	esc := &namedModel{fakeModel: scripted(concludeLeak), id: "sonnet"}
	e, s := escalator(t, primary, esc)
	e.Admit = func() string { return "升级额度已用完" }
	r, err := e.Run(context.Background(), s)
	if err != nil || r.Diagnosis.Model != "qwen" || r.Escalation == nil || r.Escalation.Skipped != "升级额度已用完" || len(esc.prompts) != 0 {
		t.Fatalf("quota: %v %+v", err, r.Escalation)
	}
	// budget / model failure: the primary's diagnosis stands, no error for the incident
	for _, merr := range []error{ErrBudget, errors.New("boom")} {
		esc := &namedModel{fakeModel: scripted(concludeLeak), id: "sonnet", err: merr}
		e, s := escalator(t, &namedModel{fakeModel: scripted(giveUp), id: "qwen"}, esc)
		r, err := e.Run(context.Background(), s)
		if err != nil || r.Diagnosis.Model != "qwen" || r.Escalation == nil || r.Escalation.Skipped == "" || r.Escalation.Primary != nil {
			t.Fatalf("%v: %v %+v", merr, err, r.Escalation)
		}
		if merr == ErrBudget && !strings.Contains(r.Escalation.Skipped, "预算") {
			t.Errorf("budget reason %q", r.Escalation.Skipped)
		}
	}
	// the primary model failed: escalated (no_conclusion), the escalation's diagnosis is used, no error
	primary = &namedModel{fakeModel: scripted(), id: "qwen", err: errors.New("connection refused")}
	esc = &namedModel{fakeModel: scripted(concludeLeak), id: "sonnet"}
	e, s = escalator(t, primary, esc)
	r, err = e.Run(context.Background(), s)
	if err != nil || r.Diagnosis.Model != "sonnet" || !strings.Contains(r.Escalation.Reason, "调用失败") {
		t.Fatalf("primary failure: %v %+v", err, r.Escalation)
	}
	// a cancelled context never escalates
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	esc = &namedModel{fakeModel: scripted(concludeLeak), id: "sonnet"}
	e, s = escalator(t, &namedModel{fakeModel: scripted(giveUp), id: "qwen"}, esc)
	if r, _ := e.Run(ctx, s); r.Escalation != nil || len(esc.prompts) != 0 {
		t.Fatalf("escalated after cancel: %+v", r.Escalation)
	}
}

func TestEscalationPolicyValidate(t *testing.T) {
	if err := (EscalationPolicy{}).Validate(); err == nil {
		t.Error("empty when accepted")
	}
	if err := (EscalationPolicy{When: []string{"always"}}).Validate(); err == nil {
		t.Error("unknown trigger accepted")
	}
	if err := (EscalationPolicy{When: []string{WhenUnknown}, MinConfidence: 2}).Validate(); err == nil {
		t.Error("min_confidence 2 accepted")
	}
	if err := (EscalationPolicy{When: EscalationTriggers, MinConfidence: 0.6}).Validate(); err != nil {
		t.Error(err)
	}
}
