package ai

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// timedSource answers by evaluation time: a readiness failure count that is 0 at the alert start and 38 later.
type timedSource struct {
	start time.Time
	ats   []time.Time
}

func (s *timedSource) Name() string { return "prom" }
func (s *timedSource) Query(_ context.Context, q port.Query) (port.Result, error) {
	s.ats = append(s.ats, q.At)
	v := 38.0
	if !q.At.After(s.start) {
		v = 0
	}
	return port.Result{Value: &v}, nil
}

// design §4.2「证据的时刻」: queries and claims are evaluated at the evaluation time by default; "at":"start" asks
// for the alert's start; a claim about a change is the same expression at both.
func TestClaimsEvaluatedAtEvaluationTime(t *testing.T) {
	start := time.Date(2026, 12, 3, 5, 0, 8, 0, time.UTC)
	eval := start.Add(5 * time.Minute)
	src := &timedSource{start: start}
	m := scripted(
		`{"action":"query","queries":[{"source":"prom","expr":"failed"},{"source":"prom","expr":"failed","at":"start"}]}`,
		`{"action":"conclude","hypotheses":[{"statement":"readiness fails since the rollout","claims":[
		   {"source":"prom","expr":"failed","expect":">= 10"},
		   {"source":"prom","expr":"failed","at":"start","expect":"== 0"}]}],
		 "conclusion":{"hypothesis":0,"cause":"readiness probe wrong","category":"probe_misconfiguration","confidence":0.8},"fix":null}`)
	d := &Diagnoser{Model: m, Sources: SourceMap{"prom": src}, Allowed: []string{"prom"}}
	s := contract.Symptom{ID: "s1", Kind: "pod-not-ready", StartsAt: start,
		Annotations: map[string]string{contract.AnnotationEvalAt: eval.Format(time.RFC3339)}}
	r, err := d.Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if r.Diagnosis.Conclusion == nil {
		t.Fatalf("no conclusion: %s", r.Diagnosis.Reason)
	}
	cl := r.Diagnosis.Hypotheses[0].Claims
	if !cl[0].Evidence.At.Equal(eval) || !cl[1].Evidence.At.Equal(start) {
		t.Fatalf("claim times %v %v", cl[0].Evidence.At, cl[1].Evidence.At)
	}
	if want := []time.Time{eval, start, eval, start}; len(src.ats) != 4 || !src.ats[0].Equal(want[0]) || !src.ats[1].Equal(want[1]) {
		t.Fatalf("query times %v", src.ats)
	}
	if !strings.Contains(m.prompts[1], "failed @start") {
		t.Fatal("the investigation log does not show which query ran at the start")
	}
	if _, ok := r.Recorded["@start failed"]; !ok {
		t.Fatalf("recorded %v", r.Recorded)
	}

	// a bad "at" fails the claim instead of silently using some time
	m2 := scripted(`{"action":"conclude","hypotheses":[{"statement":"x","claims":[{"source":"prom","expr":"failed","at":"yesterday","expect":">= 1"}]}],
		 "conclusion":{"hypothesis":0,"cause":"x","category":"probe_misconfiguration","confidence":0.5},"fix":null}`)
	d.Model = m2
	if r, _ := d.Run(context.Background(), s); r.Diagnosis.Conclusion != nil || len(r.RecheckFailures) != 1 || !strings.Contains(r.RecheckFailures[0].Note, `"at"`) {
		t.Fatalf("bad at accepted: %+v %+v", r.Diagnosis.Conclusion, r.RecheckFailures)
	}

	// without an evaluation time (offline cases, eval bundles) everything is at the start, as before
	src.ats = nil
	d.Model = scripted(`{"action":"query","queries":[{"source":"prom","expr":"failed"}]}`)
	s.Annotations = nil
	_, _ = d.Run(context.Background(), s)
	if len(src.ats) != 1 || !src.ats[0].Equal(start) {
		t.Fatalf("legacy time %v", src.ats)
	}
}

func TestAtWrittenIntoTheExpression(t *testing.T) {
	for _, c := range []struct{ expr, at, wantExpr, wantAt string }{
		{`max_over_time(x[1h]) at start`, "", `max_over_time(x[1h])`, "start"},
		{`x @start`, "", `x`, "start"},
		{`x at: "start"`, "", `x`, "start"},
		{`x at start`, "now", `x`, "now"},
		{`x @ start()`, "", `x @ start()`, ""},
		{`rate(x[5m])`, "", `rate(x[5m])`, ""},
	} {
		e, a := splitAt(c.expr, c.at)
		if e != c.wantExpr || a != c.wantAt {
			t.Errorf("%q %q → %q %q", c.expr, c.at, e, a)
		}
	}
}
