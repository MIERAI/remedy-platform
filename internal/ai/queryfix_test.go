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

func TestRepairPromQL(t *testing.T) {
	for in, want := range map[string]string{
		`rate(http_requests_total{namespace="shop",code=~"5.."[5m]})`: `rate(http_requests_total{namespace="shop",code=~"5.."}[5m])`,
		`rate(x{a="b", [5m]})`:                                 `rate(x{a="b"}[5m])`,
		`max_over_time(up{job="db"[10m:1m]})`:                  `max_over_time(up{job="db"}[10m:1m])`,
		`sum(x{status=="500"})`:                                `sum(x{status="500"})`,
		`rate(http_requests_total{namespace="shop"}[5m]) == 0`: `rate(http_requests_total{namespace="shop"}[5m]) == 0`, // untouched
		`count(up == 0)`:                                       `count(up == 0)`,
	} {
		if got, _ := RepairPromQL(in); got != want {
			t.Errorf("%s\n  got  %s\n  want %s", in, got, want)
		}
	}
}

// promFake: errors with bad_data for exprs containing "BAD", no data for "empty", 1 otherwise; lists label sets.
type promFake struct {
	asked  []string
	series []string
}

func (p *promFake) Name() string { return "prometheus" }
func (p *promFake) Query(_ context.Context, q port.Query) (port.Result, error) {
	p.asked = append(p.asked, q.Expr)
	switch {
	case strings.Contains(q.Expr, "BAD"):
		return port.Result{}, errors.New("prometheus prometheus: bad_data: 1:10: parse error: unexpected character")
	case strings.Contains(q.Expr, "empty"):
		return port.Result{}, nil
	}
	v := 1.0
	return port.Result{Value: &v, Series: 1}, nil
}
func (p *promFake) LabelSets(_ context.Context, sel string, _ time.Time, _ time.Duration, _, _ int) (map[string][]string, int, error) {
	p.series = append(p.series, sel)
	return map[string][]string{"code": {"200", "503"}, "route": {"/api"}}, 2, nil
}

func promDiag(m port.Model, p *promFake) (*Diagnoser, contract.Symptom) {
	return &Diagnoser{Model: m, Sources: SourceMap{"prometheus": p}, Allowed: []string{"prometheus"}, MaxQueries: 3},
		contract.Symptom{ID: "s", Kind: "availability-burn", StartsAt: time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC),
			Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "web"}}
}

func q(exprs ...string) string {
	var parts []string
	for _, e := range exprs {
		parts = append(parts, `{"source":"prometheus","expr":"`+strings.ReplaceAll(e, `"`, `\"`)+`"}`)
	}
	return `{"action":"query","queries":[` + strings.Join(parts, ",") + `]}`
}

// Syntax errors are free; a query without data gets the labels that exist; the [range] slip is repaired.
func TestQueryHygiene(t *testing.T) {
	p := &promFake{}
	m := scripted(q(`BAD{`, `BAD(`, `rate(http_requests_total{destination="db"[5m]}) and empty`), q(`up`, `up`, `up`))
	d, s := promDiag(m, p)
	r, err := d.Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	// budget 3: the 2 syntax errors are refunded, so all 3 of turn 1 and 2 of turn 2 fit; the last two answered with
	// data, so 2 more are granted and the third of turn 2 runs too
	if len(p.asked) != 6 {
		t.Fatalf("asked %v", p.asked)
	}
	if !strings.Contains(p.asked[2], `{destination="db"}[5m]`) {
		t.Errorf("not repaired: %s", p.asked[2])
	}
	if len(p.series) == 0 || p.series[0] != `http_requests_total{namespace="shop"}` {
		t.Errorf("label discovery %v", p.series)
	}
	all := strings.Join(m.prompts, "\n")
	for _, want := range []string{"not counted against the budget", "labels that exist for http_requests_total", "code=[200,503]", "repaired moved the [range]", "more queries granted"} {
		if !strings.Contains(all, want) {
			t.Errorf("prompts lack %q", want)
		}
	}
	if r.Queries != 4 {
		t.Errorf("counted %d queries", r.Queries)
	}
}

// Without data in the last queries, no extra queries are granted.
func TestNoBonusWithoutData(t *testing.T) {
	p := &promFake{}
	m := scripted(q(`empty_a`, `empty_b`, `empty_c`), q(`up`))
	d, s := promDiag(m, p)
	if _, err := d.Run(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	if len(p.asked) != 3 {
		t.Fatalf("asked %v", p.asked)
	}
}
