package activity

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

// intakeTSDB answers the namespace-wide inflow queries (no workload identity in them) from a fixed pair of numbers
// and hands everything else to the ordinary fake.
type intakeTSDB struct {
	*fakeTSDB
	inflow     string
	now, usual float64
	missing    bool // the inflow metric has no series
	fail       bool // the inflow queries error out
	inflowAsks int
}

func (f *intakeTSDB) Vector(ctx context.Context, expr string, at time.Time) ([]prometheus.Sample, error) {
	if !strings.Contains(expr, `"workload"`) && strings.Contains(expr, f.inflow) {
		f.inflowAsks++
		if !balanced(expr) {
			f.t.Fatalf("malformed query: %s", expr)
		}
		if f.fail {
			return nil, errors.New("query failed")
		}
		if f.missing {
			return nil, nil
		}
		v := f.now
		if strings.HasPrefix(expr, "quantile_over_time") {
			v = f.usual
		}
		return []prometheus.Sample{{Labels: map[string]string{}, Value: v}}, nil
	}
	return f.fakeTSDB.Vector(ctx, expr, at)
}

var pair = IntakePair{Inflow: "jobs_created_total", Outflow: "jobs_processed_total", Select: `app="web"`}

// consumer: a worker that completes `out` jobs/s, next to a web that takes them in (the web series is not the target's).
func consumer(out float64) []series {
	return []series{
		{name: "jobs_processed_total", now: out, usual: 7, labels: lb("pod", "worker-7d9f8c6b5-xk2pq", "namespace", "shop", "app", "worker")},
		{name: "jobs_created_total", now: 99, usual: 99, labels: lb("pod", "web-5d8b7c9f6-t4xzr", "namespace", "shop", "app", "web")},
		{name: "http_requests_total", now: 7, usual: 7, labels: lb("pod", "web-5d8b7c9f6-t4xzr", "namespace", "shop", "code", "200")},
	}
}

func runIntake(t *testing.T, ts []series, name string, pairs []IntakePair, mod func(*intakeTSDB)) (*contract.Symptom, *intakeTSDB) {
	t.Helper()
	f := &intakeTSDB{fakeTSDB: &fakeTSDB{t: t, series: ts}, inflow: pair.Inflow, now: 18.64, usual: 0.47}
	if mod != nil {
		mod(f)
	}
	s := sym("shop", name)
	if err := (&Provider{Src: f, Intake: pairs}).Enrich(context.Background(), s); err != nil {
		t.Fatalf("Enrich must not fail: %v", err)
	}
	return s, f
}

func intakeLine(doc string) string {
	for _, l := range strings.Split(doc, "\n") {
		if strings.HasPrefix(l, IntakeMarker) {
			return l
		}
	}
	return ""
}

// Intake far above processing and above its own usual level: the line is written, with both rates and the usual one.
func TestIntakeFarAboveProcessing(t *testing.T) {
	s, _ := runIntake(t, consumer(7.08), "worker", []IntakePair{pair}, nil)
	doc := s.Annotations[Annotation]
	want := "Intake vs processing: intake 18.64/s (jobs_created_total) > processing 7.08/s (jobs_processed_total); usual intake 0.47/s, now 39.7x that. " +
		"Work arrives faster than this workload completes it, so the backlog grows by about 11.56/s."
	if got := intakeLine(doc); got != want {
		t.Fatalf("intake line\n got: %q\nwant: %q\n%s", got, want, doc)
	}
	if !strings.HasPrefix(doc, "Work done by shop/worker") || !strings.Contains(doc, "claims must be queries") {
		t.Fatalf("document frame lost:\n%s", doc)
	}
	// the labels are not touched by this fact
	if s.Target.Labels[LabelSeen] != "1" || s.Target.Labels[LabelFailing] != "none" || s.Target.Labels[LabelStalled] != "none" {
		t.Fatalf("labels %v", s.Target.Labels)
	}
}

// Intake about equal to processing (the usual state): no line and, with nothing else abnormal, no document.
func TestIntakeNearProcessingSilent(t *testing.T) {
	s, _ := runIntake(t, consumer(7.08), "worker", []IntakePair{pair}, func(f *intakeTSDB) { f.now, f.usual = 7.2, 7 })
	if doc, ok := s.Annotations[Annotation]; ok {
		t.Fatalf("no document expected:\n%s", doc)
	}
	// 1.4x processing is still within IntakeRatio
	s, _ = runIntake(t, consumer(7.08), "worker", []IntakePair{pair}, func(f *intakeTSDB) { f.now, f.usual = 9.9, 1 })
	if _, ok := s.Annotations[Annotation]; ok {
		t.Fatal("intake below IntakeRatio x processing must stay silent")
	}
	// intake above processing but not above its own usual level (a consumer that is slow because processing dropped)
	s, _ = runIntake(t, consumer(2), "worker", []IntakePair{pair}, func(f *intakeTSDB) { f.now, f.usual = 9, 8 })
	if _, ok := s.Annotations[Annotation]; ok {
		t.Fatal("intake at its usual level must stay silent")
	}
}

// No pair declared: nothing about intake is queried or written; the result equals the old behaviour.
func TestIntakeNotConfigured(t *testing.T) {
	s, f := runIntake(t, consumer(7.08), "worker", nil, nil)
	if _, ok := s.Annotations[Annotation]; ok || f.inflowAsks != 0 {
		t.Fatalf("not configured: annotation %v, inflow queries %d", s.Annotations, f.inflowAsks)
	}
	// an invalid pair is ignored, not an error
	s, f = runIntake(t, consumer(7.08), "worker", []IntakePair{{Inflow: "bad name", Outflow: "jobs_processed_total"}, {Inflow: pair.Inflow, Outflow: pair.Outflow, Select: `app="x"} or up{`}}, nil)
	if _, ok := s.Annotations[Annotation]; ok || f.inflowAsks != 0 {
		t.Fatalf("invalid pair: annotation %v, inflow queries %d", s.Annotations, f.inflowAsks)
	}
}

// Metric missing, query failing, or the target has no outflow counter (not a consumer): no line, no error.
func TestIntakeMissingOrFailing(t *testing.T) {
	for name, mod := range map[string]func(*intakeTSDB){
		"inflow has no series": func(f *intakeTSDB) { f.missing = true },
		"inflow query fails":   func(f *intakeTSDB) { f.fail = true },
	} {
		s, _ := runIntake(t, consumer(7.08), "worker", []IntakePair{pair}, mod)
		if doc, ok := s.Annotations[Annotation]; ok {
			t.Errorf("%s: document expected absent:\n%s", name, doc)
		}
	}
	// outflow metric missing for the target (the declared name does not exist)
	s, _ := runIntake(t, consumer(7.08), "worker", []IntakePair{{Inflow: pair.Inflow, Outflow: "jobs_done_total"}}, nil)
	if _, ok := s.Annotations[Annotation]; ok {
		t.Fatal("outflow metric missing: no line expected")
	}
	// the elevated intake is not this target's business: web has no outflow counter
	s, f := runIntake(t, consumer(7.08), "web", []IntakePair{pair}, nil)
	if _, ok := s.Annotations[Annotation]; ok || f.inflowAsks != 0 {
		t.Fatalf("web is not a consumer: %v, inflow queries %d", s.Annotations, f.inflowAsks)
	}
}

// Not applicable = byte-identical: with a pair configured but the situation normal, the annotations and labels equal
// those of a provider without the pair, also when other facts make the document exist.
func TestIntakeNotApplicableByteIdentical(t *testing.T) {
	normal := func(f *intakeTSDB) { f.now, f.usual = 7.2, 7 }
	for _, c := range []struct {
		ts   []series
		name string
	}{
		{consumer(7.08), "worker"},
		{append(consumer(0), series{name: "worker_errors_total", now: 1.5, usual: 0, labels: lb("pod", "worker-7d9f8c6b5-xk2pq", "namespace", "shop")}), "worker"},
		{consumer(7.08), "web"},
		{consumer(7.08), "report"},
	} {
		with, _ := runIntake(t, c.ts, c.name, []IntakePair{pair}, normal)
		without, _ := runIntake(t, c.ts, c.name, nil, normal)
		if !reflect.DeepEqual(with.Annotations, without.Annotations) || !reflect.DeepEqual(with.Target.Labels, without.Target.Labels) {
			t.Errorf("%s: output differs\nwith:    %v %v\nwithout: %v %v", c.name, with.Annotations, with.Target.Labels, without.Annotations, without.Target.Labels)
		}
	}
	// and when it does apply, the only difference in a document that exists anyway is the one added line
	ts := append(consumer(0), series{name: "worker_errors_total", now: 1.5, usual: 0, labels: lb("pod", "worker-7d9f8c6b5-xk2pq", "namespace", "shop")})
	with, _ := runIntake(t, ts, "worker", []IntakePair{pair}, nil)
	without, _ := runIntake(t, ts, "worker", nil, nil)
	a, b := with.Annotations[Annotation], without.Annotations[Annotation]
	line := intakeLine(a)
	if line == "" || strings.Replace(a, line+"\n", "", 1) != b {
		t.Fatalf("expected exactly one added line:\n%s\n---\n%s", a, b)
	}
	if !reflect.DeepEqual(with.Target.Labels, without.Target.Labels) {
		t.Fatal("labels must not change")
	}
}

// Two inflow queries per applicable pair (now, usual); the wording carries no application names.
func TestIntakeMarkerAndQueries(t *testing.T) {
	_, f := runIntake(t, consumer(7.08), "worker", []IntakePair{pair}, nil)
	if f.inflowAsks != 2 {
		t.Fatalf("inflow queries %d, want 2 (now, usual)", f.inflowAsks)
	}
	if got := inflowQuery("shop", pair, "2m"); got != `sum(rate(jobs_created_total{namespace="shop",app="web"}[2m]))` {
		t.Fatalf("query %s", got)
	}
	for _, n := range []string{"orders", "worker", "storefront", "web"} {
		if strings.Contains(IntakeMarker, n) {
			t.Errorf("marker names %s", n)
		}
	}
}
