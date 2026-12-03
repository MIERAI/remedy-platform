package siblings

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

var (
	start = time.Date(2026, 12, 3, 6, 0, 0, 0, time.UTC)
	eval  = start.Add(4 * time.Minute)
)

// fakeProm answers by query shape and evaluation time.
type fakeProm struct {
	names        []string
	errNow       map[string]float64 // workload → increase at eval
	errBefore    map[string]float64
	rateNow      map[string]float64
	rateUsual    map[string]float64
	asked        []string
	times        []time.Time
	namesPattern string
}

func samples(m map[string]float64) []prometheus.Sample {
	var out []prometheus.Sample
	for w, v := range m {
		out = append(out, prometheus.Sample{Labels: map[string]string{"workload": w}, Value: v})
	}
	return out
}

func (f *fakeProm) Vector(_ context.Context, expr string, at time.Time) ([]prometheus.Sample, error) {
	f.asked, f.times = append(f.asked, expr), append(f.times, at)
	switch {
	case strings.HasPrefix(expr, "group by (__name__)"):
		f.namesPattern = expr
		var out []prometheus.Sample
		for _, n := range f.names {
			out = append(out, prometheus.Sample{Labels: map[string]string{"__name__": n}, Value: 1})
		}
		return out, nil
	case strings.Contains(expr, "increase("):
		if at.Equal(eval) {
			return samples(f.errNow), nil
		}
		return samples(f.errBefore), nil
	case strings.HasPrefix(expr, "quantile_over_time"):
		return samples(f.rateUsual), nil
	case strings.Contains(expr, "rate("):
		return samples(f.rateNow), nil
	}
	return nil, nil
}

func sym() *contract.Symptom {
	return &contract.Symptom{StartsAt: start, Kind: "availability-burn",
		Target:      contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "web"},
		Annotations: map[string]string{contract.AnnotationEvalAt: eval.Format(time.RFC3339)}}
}

// A shared dependency fails: the worker's errors rise and its throughput stops while the alert is on web.
func TestSiblingErrorsAndStall(t *testing.T) {
	f := &fakeProm{names: []string{"worker_errors_total", "worker_jobs_total", "web_errors_total"},
		errNow: map[string]float64{"worker": 6, "web": 40}, errBefore: map[string]float64{"worker": 0, "web": 0},
		rateNow: map[string]float64{"worker": 0}, rateUsual: map[string]float64{"worker": 2.1}}
	s := sym()
	if err := (&Provider{Src: f}).Enrich(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	if s.Target.Labels[LabelErrors] != "worker" || s.Target.Labels[LabelStalled] != "worker" {
		t.Fatalf("labels %v", s.Target.Labels)
	}
	doc := s.Annotations[Annotation]
	for _, want := range []string{"worker: worker_errors_total +6", "worker: worker_jobs_total 0/s now, usually 2.1/s", "what they share", "not the alert's target web"} {
		if !strings.Contains(doc, want) {
			t.Errorf("doc lacks %q:\n%s", want, doc)
		}
	}
	if strings.Contains(doc, "web:") {
		t.Error("the target itself is listed as a sibling")
	}
	// fixed times: names / now at the evaluation time, "before" at start − 15m
	if !strings.Contains(f.asked[1], "[540s]") { // the error window reaches back to the start: 4m + 5m
		t.Fatalf("error window: %s", f.asked[1])
	}
	if !f.times[0].Equal(eval) || !f.times[2].Equal(start.Add(-DefaultGap)) {
		t.Fatalf("times %v", f.times)
	}
}

// Nothing unusual: no document (irrelevant documents steer small models off course), labels still written.
func TestQuietSiblingsNoDocument(t *testing.T) {
	f := &fakeProm{names: []string{"worker_errors_total", "worker_jobs_total"},
		errNow: map[string]float64{"worker": 3}, errBefore: map[string]float64{"worker": 3}, // as usual
		rateNow: map[string]float64{"worker": 2}, rateUsual: map[string]float64{"worker": 2.1}}
	s := sym()
	_ = (&Provider{Src: f}).Enrich(context.Background(), s)
	if _, ok := s.Annotations[Annotation]; ok {
		t.Fatalf("document for a quiet namespace: %s", s.Annotations[Annotation])
	}
	if s.Target.Labels[LabelErrors] != "none" || s.Target.Labels[LabelStalled] != "none" {
		t.Fatalf("labels %v", s.Target.Labels)
	}
	// an idle workload (usual < MinRate) is not "stalled"
	f = &fakeProm{names: []string{"report_jobs_total"}, rateNow: map[string]float64{"report": 0}, rateUsual: map[string]float64{"report": 0.01}}
	s = sym()
	_ = (&Provider{Src: f}).Enrich(context.Background(), s)
	if s.Target.Labels[LabelStalled] != "none" {
		t.Fatalf("idle counted as stalled: %v", s.Target.Labels)
	}
}

func TestPatternsConfigurable(t *testing.T) {
	f := &fakeProm{names: []string{"queue_dead_letters_total"}, errNow: map[string]float64{"consumer": 9}}
	s := sym()
	_ = (&Provider{Src: f, Errors: `.+_dead_letters_total`}).Enrich(context.Background(), s)
	if !strings.Contains(f.namesPattern, `.+_dead_letters_total|`) || s.Target.Labels[LabelErrors] != "consumer" {
		t.Fatalf("%s %v", f.namesPattern, s.Target.Labels)
	}
	if _, err := (&Provider{Src: f, Errors: "("}).Facts(context.Background(), "shop", "web", start, eval); err == nil {
		t.Fatal("bad pattern accepted")
	}
	e, n, u := Queries("shop", "x_total", 5*time.Minute, time.Hour)
	for _, q := range []string{e, n, u} {
		if !strings.Contains(q, `label_replace(`) || !strings.Contains(q, `x_total{namespace="shop"}`) {
			t.Fatal(q)
		}
	}
}
