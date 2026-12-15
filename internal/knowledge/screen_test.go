package knowledge

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/rule"
)

const screenRule = `{"schema":"rule/v1","id":"heap-leak","category":"memory_leak","when":{"target_kind":["k8s-workload"]},
 "evidence":[{"name":"heap","source":"bundle","query":"metric:heap"}],
 "match":"heap > 100","cause":"堆内存泄漏","layer":"L3",
 "fix":{"plugin":"issue","op":"open-issue","fields":{"title":"堆内存泄漏"}},"priority":10}`

var screenNow = time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

func screenCompiled(t *testing.T) *rule.Compiled {
	t.Helper()
	rs, err := rule.Parse([]byte(screenRule), "t")
	if err != nil {
		t.Fatal(err)
	}
	return rs[0]
}

// heapCase: a case whose heap evidence is v (nil = not recorded), on workload name.
func heapCase(id, name string, v *float64, x contract.CaseExpect) *contract.Case {
	rec := map[string]contract.Recorded{}
	if v != nil {
		rec["heap"] = contract.Recorded{Value: v}
	}
	return &contract.Case{Schema: contract.SchemaCase, ID: id, Recorded: rec, Expect: x,
		Symptom: contract.Symptom{ID: id, Kind: "custom", Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: name}}}
}

func f(v float64) *float64 { return &v }

func verified(inc, cat string) contract.Outcome {
	return contract.Outcome{Schema: contract.SchemaOutcome, Incident: inc, Category: cat, By: "ai", State: contract.OutcomeResolved,
		Verified: []string{contract.VerifiedSymptom, contract.VerifiedCause}, At: screenNow}
}

// screenFixture: two verified memory_leak sources with distinct signatures, a past cpu incident the rule does not
// fire on, and a normal corpus case it does not fire on: passes the default policy.
func screenFixture(t *testing.T) ScreenInput {
	r := screenCompiled(t)
	src1, src2 := heapCase("INC-1", "api", f(500), contract.CaseExpect{}), heapCase("INC-2", "web", f(800), contract.CaseExpect{})
	past := heapCase("INC-3", "api", f(10), contract.CaseExpect{})
	normal := heapCase("normal-1", "api", f(20), contract.CaseExpect{NoMatch: true})
	return ScreenInput{
		Rule:       r,
		Envelope:   CandidateEnvelope(contract.Rule{ID: r.ID, Category: r.Category}, ByModel, "m", []string{"INC-2", "INC-1"}),
		Outcomes:   []contract.Outcome{verified("INC-1", "memory_leak"), verified("INC-2", "memory_leak"), verified("INC-3", "cpu_saturation")},
		Signatures: map[string]string{"INC-1": CaseSignature(src1), "INC-2": CaseSignature(src2)},
		Cases: []ScreenCase{CaseScreen(src1, CasePast, "memory_leak"), CaseScreen(past, CasePast, "cpu_saturation"),
			CaseScreen(normal, CaseCorpus, "")},
		Policy: DefaultPolicy,
	}
}

func TestScreenPasses(t *testing.T) {
	in := screenFixture(t)
	r := Screen(context.Background(), in)
	// INC-1 is a source: excluded from the screening cases
	if !r.Pass || len(r.VerifiedCases) != 2 || r.Signatures != 2 || r.Cases != 2 || len(r.WrongFires) != 0 || r.Entry != "heap-leak@1" {
		t.Fatalf("%+v", r)
	}
	if !strings.HasPrefix(r.Policy, PolicyVersion+" sha256:") || !strings.HasPrefix(r.Corpus, "sha256:") {
		t.Errorf("refs %s %s", r.Policy, r.Corpus)
	}
}

func TestScreenMinVerifiedCases(t *testing.T) {
	in := screenFixture(t)
	// INC-2's cure was a rollout and INC-1 only cleared the alert: neither is a verified cause
	in.Outcomes[0].Verified = []string{contract.VerifiedSymptom, contract.VerifiedTrigger}
	in.Outcomes[1].Cure = contract.CureRollout
	r := Screen(context.Background(), in)
	if r.Pass || len(r.VerifiedCases) != 0 || !strings.Contains(strings.Join(r.Reasons, ";"), "0 verified source cases") {
		t.Fatalf("%+v", r)
	}
	// one verified case: below 2
	in = screenFixture(t)
	in.Outcomes = in.Outcomes[1:]
	if r := Screen(context.Background(), in); r.Pass || !strings.Contains(r.Reasons[0], "1 verified source cases") {
		t.Fatalf("%+v", r)
	}
	// a human's "incorrect" with another actual category is not a verified case of this one
	in = screenFixture(t)
	in.Outcomes[0].Human, in.Outcomes[0].Actual = "incorrect", "cpu_saturation"
	if r := Screen(context.Background(), in); r.Pass || len(r.VerifiedCases) != 1 {
		t.Fatalf("%+v", r)
	}
	// a policy of 1 accepts one (with 1 signature)
	in = screenFixture(t)
	in.Outcomes = in.Outcomes[1:]
	in.Policy.MinVerifiedCases, in.Policy.DistinctSignatures = 1, 1
	if r := Screen(context.Background(), in); !r.Pass {
		t.Fatalf("%+v", r)
	}
}

func TestScreenDistinctSignatures(t *testing.T) {
	in := screenFixture(t)
	// the same instance recorded twice: one signature
	in.Signatures["INC-2"] = in.Signatures["INC-1"]
	r := Screen(context.Background(), in)
	if r.Pass || r.Signatures != 1 || !strings.Contains(strings.Join(r.Reasons, ";"), "1 distinct feature signatures") {
		t.Fatalf("%+v", r)
	}
	// a source without a case: named
	delete(in.Signatures, "INC-2")
	if r := Screen(context.Background(), in); r.Pass || !strings.Contains(strings.Join(r.Reasons, ";"), "no case recorded for INC-2") {
		t.Fatalf("%+v", r)
	}
	// signatures: values rounded to 3 digits, the target and the recorded keys count
	a := heapCase("a", "api", f(500.01), contract.CaseExpect{})
	if CaseSignature(a) != CaseSignature(heapCase("b", "api", f(500.02), contract.CaseExpect{NoMatch: true})) {
		t.Error("rounding")
	}
	if CaseSignature(a) == CaseSignature(heapCase("a", "web", f(500.01), contract.CaseExpect{})) ||
		CaseSignature(a) == CaseSignature(heapCase("a", "api", f(600), contract.CaseExpect{})) {
		t.Error("distinct instances share a signature")
	}
}

func TestScreenFalseFires(t *testing.T) {
	ctx := context.Background()
	// a past incident correctly diagnosed as another category, on which the candidate concludes
	in := screenFixture(t)
	in.Cases = append(in.Cases, CaseScreen(heapCase("INC-4", "api", f(900), contract.CaseExpect{}), CasePast, "cpu_saturation"))
	r := Screen(ctx, in)
	if r.Pass || len(r.WrongFires) != 1 || r.WrongFires[0] != (Fire{Case: "INC-4", Kind: CasePast, Truth: "cpu_saturation"}) {
		t.Fatalf("%+v", r)
	}
	// a control case (nothing should conclude)
	in = screenFixture(t)
	in.Cases = append(in.Cases, CaseScreen(heapCase("control-1", "api", f(900), contract.CaseExpect{NoMatch: true}), CaseCorpus, ""))
	if r := Screen(ctx, in); r.Pass || !strings.Contains(strings.Join(r.Reasons, ";"), "control-1 (corpus, is no fault)") {
		t.Fatalf("%+v", r)
	}
	// a case of its own category is not a false fire
	in = screenFixture(t)
	in.Cases = append(in.Cases, CaseScreen(heapCase("leak-2", "api", f(900), contract.CaseExpect{}), CaseCorpus, "memory_leak"))
	if r := Screen(ctx, in); !r.Pass {
		t.Fatalf("%+v", r)
	}
	// max_false_fires 1 allows one
	in = screenFixture(t)
	in.Cases = append(in.Cases, CaseScreen(heapCase("control-1", "api", f(900), contract.CaseExpect{NoMatch: true}), CaseCorpus, ""))
	in.Policy.MaxFalseFires = 1
	if r := Screen(ctx, in); !r.Pass || len(r.WrongFires) != 1 {
		t.Fatalf("%+v", r)
	}
	// a case without the candidate's evidence is not evaluable, and nothing evaluable fails
	in = screenFixture(t)
	in.Cases = []ScreenCase{CaseScreen(heapCase("old", "api", nil, contract.CaseExpect{NoMatch: true}), CaseCorpus, "")}
	if r := Screen(ctx, in); r.Pass || r.Cases != 0 || len(r.Unevaluated) != 1 || !strings.Contains(strings.Join(r.Reasons, ";"), "nothing to screen against") {
		t.Fatalf("%+v", r)
	}
}

func TestApplyScreen(t *testing.T) {
	in := screenFixture(t)
	env := in.Envelope
	ApplyScreen(&env, Screen(context.Background(), in), screenNow)
	s := env.Screening
	if env.Status != StatusShadow || s == nil || s.Result != contract.ScreenPass || s.VerifiedCases != 2 || s.Signatures != 2 ||
		s.Cases != 2 || !s.At.Equal(screenNow) || len(env.History) != 1 || env.History[0].To != StatusShadow {
		t.Fatalf("%+v %+v", env, s)
	}
	if err := env.Check(KindRule, "heap-leak"); err != nil {
		t.Fatal(err)
	}
	in.Outcomes = nil
	ApplyScreen(&env, Screen(context.Background(), in), screenNow)
	if env.Status != StatusDemoted || env.Screening.Result != contract.ScreenFail || len(env.History) != 2 ||
		!strings.HasPrefix(env.History[1].Why, "screen failed: ") {
		t.Fatalf("%+v", env)
	}
}

func TestWithEnvelope(t *testing.T) {
	src := "# a candidate\nschema: rule/v1\nid: heap-leak\ncategory: memory_leak\nwhen:\n  target_kind: [k8s-workload]\n" +
		"evidence:\n  - {name: heap, source: bundle, query: \"metric:heap\"}\nmatch: heap > 100\ncause: 堆内存泄漏\nlayer: L3\n" +
		"fix: {plugin: issue, op: open-issue, fields: {title: x}}\npriority: 10\n"
	env := CandidateEnvelope(contract.Rule{ID: "heap-leak", Category: "memory_leak"}, ByModel, "m", []string{"INC-1"})
	b, err := WithEnvelope([]byte(src), env, "c.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(b), "# a candidate\nknowledge:\n") || !strings.HasSuffix(string(b), "priority: 10\n") {
		t.Fatalf("%s", b)
	}
	// replaced, not added twice; the body is kept
	env.Status = StatusDemoted
	b2, err := WithEnvelope(b, env, "c.yaml")
	if err != nil {
		t.Fatal(err)
	}
	rs, _ := rule.Parse(b2, "c.yaml")
	if strings.Count(string(b2), "knowledge:") != 1 || rs[0].Knowledge.Status != StatusDemoted ||
		rs[0].Knowledge.Provenance.Incidents[0] != "INC-1" || !strings.Contains(string(b2), "match: heap > 100\n") {
		t.Fatalf("%s", b2)
	}
}

func TestLedgerScreen(t *testing.T) {
	r := screenCompiled(t)
	cases := map[string]*contract.Case{
		"INC-1":           heapCase("INC-1", "api", nil, contract.CaseExpect{NoMatch: true}), // the AI's recording
		"heap-leak-inc-1": heapCase("heap-leak-inc-1", "api", f(500), contract.CaseExpect{Rule: "heap-leak"}),
		"INC-3":           heapCase("INC-3", "api", f(10), contract.CaseExpect{NoMatch: true}),
		"INC-5":           heapCase("INC-5", "api", f(10), contract.CaseExpect{NoMatch: true}), // only report-only: no truth
		"oom-1":           heapCase("oom-1", "api", f(10), contract.CaseExpect{Rule: "oom-rule"}),
		"lookalike-1":     heapCase("lookalike-1", "api", f(10), contract.CaseExpect{Rule: "unknown"}),
	}
	outs := []contract.Outcome{verified("INC-1", "memory_leak"), verified("INC-3", "cpu_saturation"),
		{Incident: "INC-5", State: "report-only", Category: "memory_leak"}}
	sc, sigs := LedgerScreen(outs, cases, r, []string{"INC-1"}, func(id string) string {
		if id == "oom-rule" {
			return "oom"
		}
		return ""
	})
	if sigs["INC-1"] != CaseSignature(cases["heap-leak-inc-1"]) {
		t.Error("the replay case signs the source")
	}
	var got []string
	for _, c := range sc {
		got = append(got, c.ID+"/"+c.Kind+"/"+c.Truth)
	}
	if strings.Join(got, ",") != "INC-1/past/memory_leak,INC-3/past/cpu_saturation,oom-1/corpus/oom" {
		t.Fatalf("%v", got)
	}
}

func TestPolicyCheck(t *testing.T) {
	if err := DefaultPolicy.Check(); err != nil {
		t.Fatal(err)
	}
	for _, mut := range []func(*Policy){
		func(p *Policy) { p.MinVerifiedCases = 0 },
		func(p *Policy) { p.DistinctSignatures = 3 },
		func(p *Policy) { p.MaxFalseFires = -1 },
		func(p *Policy) { p.PromoteConsecutive = 0 },
		func(p *Policy) { p.ShadowFailures = 0 },
		func(p *Policy) { p.DemoteFailures = 6 },
	} {
		p := DefaultPolicy
		mut(&p)
		if p.Check() == nil {
			t.Errorf("%+v accepted", p)
		}
	}
	p := DefaultPolicy
	p.PromoteConsecutive = 4
	if p.Ref() == DefaultPolicy.Ref() {
		t.Error("ref ignores a threshold")
	}
}
