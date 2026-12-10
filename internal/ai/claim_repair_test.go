package ai

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// mapSource answers a query from a table: a float, or an error (a PromQL-style parse error).
type mapSource struct {
	vals  map[string]float64
	seen  []string
	parse string // error text for an expr not in vals
}

func (m *mapSource) Name() string { return "prom" }
func (m *mapSource) Query(_ context.Context, q port.Query) (port.Result, error) {
	m.seen = append(m.seen, q.Expr)
	v, ok := m.vals[q.Expr]
	if !ok {
		return port.Result{}, errors.New(m.parse)
	}
	return port.Result{Value: &v, Series: 1}, nil
}

const parseErrText = `prometheus: bad_data: invalid parameter "query": 1:20: parse error: unexpected identifier "api" inside braces`

func conclude(claims string, conf string) string {
	return `{"action":"conclude","hypotheses":[{"statement":"h","claims":[` + claims + `]}],
	 "conclusion":{"hypothesis":0,"cause":"c","category":"cpu_saturation","confidence":` + conf + `},"fix":null}`
}

func claim(expr, expect string) string {
	b := strings.NewReplacer(`"`, `\"`).Replace(expr)
	return `{"source":"prom","expr":"` + b + `","expect":"` + expect + `"}`
}

const (
	goodExpr = `restarts{job="api"}`
	badExpr  = `restarts{job=api}x(`
	okExpr   = `limits{c="w"}`
)

func runClaims(t *testing.T, maxTurns int, replies ...string) (*Run, *fakeModel) {
	t.Helper()
	src := &mapSource{vals: map[string]float64{goodExpr: 3, okExpr: 0.2}, parse: parseErrText}
	m := scripted(replies...)
	d := &Diagnoser{Model: m, Sources: SourceMap{"prom": src}, Allowed: []string{"prom"}, MaxTurns: maxTurns}
	r, err := d.Run(context.Background(), contract.Symptom{ID: "s", StartsAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	return r, m
}

func TestClaimRepairPaths(t *testing.T) {
	good, ok := claim(goodExpr, ">= 1"), claim(okExpr, "== 0.2")
	bad := claim(badExpr, ">= 1")
	falseC := claim(goodExpr, ">= 100")
	for _, tc := range []struct {
		name        string
		maxTurns    int
		replies     []string
		accepted    bool
		repairTurns int
		turns       int
		conf        float64
		unverified  int
		feedback    string // must appear in the model's second prompt
	}{
		{name: "evaluated-false is not repaired", replies: []string{conclude(falseC, "0.9"), conclude(good, "0.9")},
			accepted: true, turns: 2, conf: 0.9, feedback: "does not hold"},
		{name: "unparsable then repaired", replies: []string{conclude(bad+","+ok, "0.8"), conclude(good+","+ok, "0.8")},
			accepted: true, repairTurns: 1, turns: 2, conf: 0.8, feedback: "NOT a refutation"},
		{name: "unparsable then dropped", replies: []string{conclude(bad+","+ok, "0.8"), conclude(ok, "0.8")},
			accepted: true, repairTurns: 1, turns: 2, conf: 0.8, feedback: "parse error"},
		{name: "unparsable twice, other evidence holds", replies: []string{conclude(bad+","+ok, "0.9"), conclude(bad+","+ok, "0.9")},
			accepted: true, repairTurns: 1, turns: 2, conf: UnverifiedConfidenceCap, unverified: 1, feedback: "unexpected identifier"},
		{name: "unparsable twice, nothing else", replies: []string{conclude(bad, "0.9"), conclude(bad, "0.9"), conclude(bad, "0.9"), conclude(bad, "0.9")},
			accepted: false, repairTurns: 1, turns: 4, feedback: "parse error"},
		{name: "unparsable and a false claim: ordinary revision", replies: []string{conclude(bad+","+falseC, "0.9"), conclude(good, "0.9")},
			accepted: true, turns: 2, conf: 0.9, feedback: "does not hold"},
		{name: "last turn: no repair turn, unverified", maxTurns: 1, replies: []string{conclude(bad+","+ok, "0.9")},
			accepted: true, turns: 1, conf: UnverifiedConfidenceCap, unverified: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, m := runClaims(t, tc.maxTurns, tc.replies...)
			c := r.Diagnosis.Conclusion
			if (c != nil) != tc.accepted {
				t.Fatalf("accepted=%v want %v (%s)", c != nil, tc.accepted, r.Diagnosis.Reason)
			}
			if r.RepairTurns != tc.repairTurns || r.Turns != tc.turns || len(r.Unverified) != tc.unverified {
				t.Fatalf("repair_turns=%d turns=%d unverified=%v; want %d %d %d", r.RepairTurns, r.Turns, r.Unverified, tc.repairTurns, tc.turns, tc.unverified)
			}
			if c != nil && c.Confidence != tc.conf {
				t.Fatalf("confidence %v want %v", c.Confidence, tc.conf)
			}
			if tc.feedback != "" && (len(m.prompts) < 2 || !strings.Contains(m.prompts[1], tc.feedback)) {
				t.Fatalf("second prompt lacks %q", tc.feedback)
			}
			if tc.repairTurns == 0 && tc.unverified == 0 {
				for _, f := range r.RecheckFailures {
					if f.Expr == badExpr && !f.Unevaluable {
						t.Fatalf("unparsable claim recorded as false: %+v", f)
					}
				}
			}
		})
	}
}

// An unparsable claim alone never confirms a hypothesis, however it was written.
func TestUnparsableClaimNeverConfirms(t *testing.T) {
	r, _ := runClaims(t, 0, conclude(claim(badExpr, ">= 0"), "1"), conclude(claim(badExpr, ">= 0"), "1"), conclude(claim(badExpr, ">= 0"), "1"))
	if r.Diagnosis.Conclusion != nil {
		t.Fatalf("accepted on an unparsable claim")
	}
	for _, h := range r.Diagnosis.Hypotheses {
		if h.Accepted {
			t.Fatal("hypothesis accepted")
		}
	}
}

func TestDeterministicLabelQuoteRepair(t *testing.T) {
	src := &mapSource{vals: map[string]float64{goodExpr: 3}, parse: parseErrText}
	m := scripted(conclude(claim(`restarts{job=api}`, ">= 1"), "0.8"))
	d := &Diagnoser{Model: m, Sources: SourceMap{"prom": src}, Allowed: []string{"prom"}}
	r, _ := d.Run(context.Background(), contract.Symptom{ID: "s", StartsAt: time.Now()})
	if r.Diagnosis.Conclusion == nil || r.Turns != 1 || r.RepairTurns != 0 || len(r.Unverified) != 0 {
		t.Fatalf("not repaired deterministically: %+v turns=%d", r.Diagnosis, r.Turns)
	}
	if len(r.Repairs) != 1 || !strings.Contains(r.Repairs[0], goodExpr) {
		t.Fatalf("repairs: %v", r.Repairs)
	}
	if got := r.Diagnosis.Hypotheses[0].Claims[0].Evidence.Query; got != goodExpr {
		t.Fatalf("evidence query %q", got)
	}
	if _, ok := r.Recorded[goodExpr]; !ok {
		t.Fatalf("repaired query not recorded: %v", r.Recorded)
	}
}

func TestQuoteLabelValues(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{`up{job=api}`, `up{job="api"}`},
		{`up{job=api, ns=~web-.*}`, `up{job="api", ns=~"web-.*"}`},
		{`sum(rate(x{a=b,c!=d}[5m])) by (a)`, `sum(rate(x{a="b",c!="d"}[5m])) by (a)`},
		{`up{job="api"}`, ""},
		{`up{job='api',x=y}`, `up{job='api',x="y"}`},
		{`up{job=~"a|b"} / on() up{k=v}`, `up{job=~"a|b"} / on() up{k="v"}`},
		{`up{job=a"b}`, ""},
		{`up`, ""},
		{`up{x=a\d+}`, `up{x="a\\d+"}`},
	} {
		got, ok := QuoteLabelValues(tc.in)
		if tc.want == "" {
			if ok {
				t.Errorf("%s: changed to %s", tc.in, got)
			}
			continue
		}
		if !ok || got != tc.want {
			t.Errorf("%s: got %q ok=%v want %q", tc.in, got, ok, tc.want)
		}
	}
}
