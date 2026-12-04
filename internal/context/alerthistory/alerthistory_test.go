package alerthistory

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

type fakeQ struct {
	frac, cur, base float64
	asked           []port.Query
}

func (f *fakeQ) Query(_ context.Context, q port.Query) (port.Result, error) {
	f.asked = append(f.asked, q)
	v := 0.0
	switch {
	case strings.HasPrefix(q.Expr, "avg_over_time"):
		v = f.frac
	case strings.HasPrefix(q.Expr, "quantile_over_time"):
		v = f.base
	case strings.HasPrefix(q.Expr, "max(("):
		v = f.cur
	}
	return port.Result{Value: &v, Series: 1}, nil
}

type fakeRules struct{}

func (fakeRules) AlertRules(context.Context) ([]prometheus.AlertRule, error) {
	return []prometheus.AlertRule{{Name: "ProxyErrors", Query: `sum by (service) (rate(errors_total{service="proxy"}[5m])) > 0.1`, Labels: map[string]string{"severity": "warning"}}}, nil
}

func sym() contract.Symptom {
	return contract.Symptom{Source: "prometheus-alerts", StartsAt: time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC),
		Labels: map[string]string{"alertname": "ProxyErrors", "service": "proxy", "severity": "warning"},
		Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "proxy"}}
}

func run(t *testing.T, q *fakeQ) contract.Symptom {
	t.Helper()
	s := sym()
	p := &Provider{Q: q, Rules: fakeRules{}, Now: func() time.Time { return s.StartsAt.Add(5 * time.Minute) }}
	if err := p.Enrich(context.Background(), &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestChronicNotWorse(t *testing.T) {
	q := &fakeQ{frac: 0.8, cur: 0.3, base: 0.25}
	s := run(t, q)
	l := s.Target.Labels
	if l[LabelChronic] != "1" || l[LabelWorse] != "0" || l[LabelFiringFrac] != "0.80" || !Weak(l) ||
		!strings.Contains(s.Annotations[Annotation], "80%") || !strings.Contains(s.Annotations[Annotation], "weak root candidate") {
		t.Fatalf("%v %q", l, s.Annotations[Annotation])
	}
	// the window ends before the start: the current firing does not count as history
	if at := q.asked[0].At; !at.Equal(s.StartsAt.Add(-15*time.Minute)) || !strings.Contains(q.asked[0].Expr, `alertname="ProxyErrors"`) ||
		!strings.Contains(q.asked[0].Expr, "[6h:1m]") {
		t.Fatalf("history query %+v", q.asked[0])
	}
	if !strings.Contains(q.asked[1].Expr, `and on(service) ALERTS{`) {
		t.Fatalf("worse query %s", q.asked[1].Expr)
	}
}

// Negative: a chronic alert that clearly got worse (step change) stays a real signal.
func TestChronicButWorse(t *testing.T) {
	s := run(t, &fakeQ{frac: 0.9, cur: 2.0, base: 0.25})
	if l := s.Target.Labels; l[LabelChronic] != "1" || l[LabelWorse] != "1" || Weak(l) || !strings.Contains(s.Annotations[Annotation], "step change") {
		t.Fatalf("%v", l)
	}
}

func TestNotChronic(t *testing.T) {
	q := &fakeQ{frac: 0.1}
	s := run(t, q)
	if l := s.Target.Labels; l[LabelChronic] != "0" || Weak(l) || s.Annotations[Annotation] != "" || len(q.asked) != 1 {
		t.Fatalf("%v %d", l, len(q.asked))
	}
	// not an alert: nothing read
	q = &fakeQ{frac: 1}
	s = sym()
	s.Source = "manual"
	if err := (&Provider{Q: q}).Enrich(context.Background(), &s); err != nil || len(q.asked) != 0 || s.Target.Labels != nil {
		t.Fatal("non-alert enriched")
	}
}
