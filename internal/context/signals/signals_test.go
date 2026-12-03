package signals

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

var start = time.Date(2026, 12, 1, 21, 51, 6, 0, time.UTC)

type fakeProm struct {
	rate, baseline, replicas []prometheus.Sample
	rateNow                  []prometheus.Sample // the query with no time (diagnosis time); nil = same as rate
	probes                   []prometheus.Sample
	probesLater              []prometheus.Sample // at a time after start (nil = same as probes)
	at                       map[string]time.Time
}

func (f *fakeProm) Vector(_ context.Context, expr string, at time.Time) ([]prometheus.Sample, error) {
	if f.at == nil {
		f.at = map[string]time.Time{}
	}
	switch {
	case strings.HasPrefix(expr, "quantile_over_time("):
		f.at["baseline"] = at
		return f.baseline, nil
	case strings.HasPrefix(expr, "max_over_time((sum(rate(http_requests_total"):
		f.at["now"] = at
		if f.rateNow != nil {
			return f.rateNow, nil
		}
		return f.rate, nil
	case strings.HasPrefix(expr, "sum(rate(http_requests_total"):
		f.at["rate"] = at
		return f.rate, nil
	case strings.Contains(expr, "kube_deployment_spec_replicas"):
		return f.replicas, nil
	case strings.Contains(expr, "prober_probe_total"):
		f.at["probes"] = at
		if f.probesLater != nil && at.After(start) {
			return f.probesLater, nil
		}
		return f.probes, nil
	}
	return nil, nil
}

func v(x float64) []prometheus.Sample { return []prometheus.Sample{{Value: x}} }

func probe(c, typ, res string, n float64) prometheus.Sample {
	return prometheus.Sample{Labels: map[string]string{"container": c, "probe_type": typ, "result": res}, Value: n}
}

func sym(name string) *contract.Symptom {
	return &contract.Symptom{StartsAt: start, Target: contract.Target{Kind: "k8s-workload", Namespace: "storefront-zoo", Name: name,
		Labels: map[string]string{"keep": "1"}}}
}

func TestSpike(t *testing.T) {
	f := &fakeProm{rate: v(152), baseline: v(4.55), replicas: v(2)}
	s := sym("web")
	if err := (&Provider{Src: f}).Enrich(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	l := s.Target.Labels
	if l[LabelLoadRatio] != "33.4" || l[LabelReplicas] != "2" || l[LabelReplicasToFit] != "8" || l["keep"] != "1" {
		t.Fatalf("labels %v", l)
	}
	if !f.at["rate"].Equal(start) || !f.at["baseline"].Equal(start.Add(-15*time.Minute)) || !f.at["probes"].Equal(start) || !f.at["now"].IsZero() {
		t.Fatalf("times %v", f.at)
	}
	if txt := s.Annotations[AnnotationLoad]; !strings.Contains(txt, "×33.4") || !strings.Contains(txt, "traffic_spike") {
		t.Fatalf("text %q", txt)
	}
	if _, ok := s.Annotations[AnnotationProbes]; l[LabelLivenessFailed] != "" || ok {
		t.Fatalf("no prober data → label empty, no document: %v %q", l, s.Annotations[AnnotationProbes])
	}
}

// the negative case (zoo cpu-stress): traffic flat → ratio ≈ 1, no suggestion, the text says it is not traffic
func TestFlat(t *testing.T) {
	s := sym("api")
	if err := (&Provider{Src: &fakeProm{rate: v(3.99), baseline: v(4.03), replicas: v(2)}}).Enrich(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	if s.Target.Labels[LabelLoadRatio] != "0.99" || s.Target.Labels[LabelReplicasToFit] != "" {
		t.Fatalf("labels %v", s.Target.Labels)
	}
	// flat traffic on a symptom that is not CPU throttling (db-down's availability burn): no document at all
	if _, ok := s.Annotations[AnnotationLoad]; ok {
		t.Fatalf("flat traffic, not CPU: document %q", s.Annotations[AnnotationLoad])
	}
	// and the text, where it is used, does not steer towards cpu_saturation
	if txt := (Load{Ratio: ptr(0.99), RatioNow: ptr(1)}).Text("ns", "api", start, false); !strings.Contains(txt, "not traffic_spike") || strings.Contains(txt, "cpu_saturation") {
		t.Fatalf("text %q", txt)
	}
}

func TestNoBaselineOrMetric(t *testing.T) {
	s := sym("web")
	s.Kind = KindCPUThrottling
	_ = (&Provider{Src: &fakeProm{rate: v(30), baseline: v(0.01), replicas: v(2)}}).Enrich(context.Background(), s)
	if s.Target.Labels[LabelLoadRatio] != "" || !strings.Contains(s.Annotations[AnnotationLoad], "no usable baseline") {
		t.Fatalf("idle baseline: %v %q", s.Target.Labels, s.Annotations[AnnotationLoad])
	}
	s = sym("worker")
	s.Kind = KindCPUThrottling
	_ = (&Provider{Src: &fakeProm{}}).Enrich(context.Background(), s)
	if s.Target.Labels[LabelLoadRate] != "" || !strings.Contains(s.Annotations[AnnotationLoad], "no request metric") {
		t.Fatalf("no metric: %v %q", s.Target.Labels, s.Annotations[AnnotationLoad])
	}
}

func TestProbes(t *testing.T) {
	s := sym("api")
	f := &fakeProm{probes: []prometheus.Sample{probe("api", "Liveness", "failed", 25.6), probe("api", "Liveness", "successful", 13.8),
		probe("api", "Readiness", "successful", 87.4), probe("api", "Readiness", "failed", 0)}}
	_ = (&Provider{Src: f}).Enrich(context.Background(), s)
	l := s.Target.Labels
	if l[LabelLivenessFailed] != "26" || l[LabelReadinessOK] != "87" || l[LabelReadinessFailed] != "0" {
		t.Fatalf("labels %v", l)
	}
	if !strings.Contains(s.Annotations[AnnotationProbes], "liveness probe itself is wrong") {
		t.Fatalf("text %q", s.Annotations[AnnotationProbes])
	}
}

func TestSuggest(t *testing.T) {
	for _, c := range []struct {
		n     int
		ratio float64
		want  int
	}{{2, 1.2, 0}, {2, 1.6, 4}, {2, 3, 6}, {2, 1000, 8}, {20, 100, 50}, {50, 10, 0}, {0, 10, 0}} {
		if got := Suggest(c.n, c.ratio); got != c.want {
			t.Errorf("Suggest(%d, %v) = %d, want %d", c.n, c.ratio, got, c.want)
		}
	}
}

func TestQueries(t *testing.T) {
	r, b, n := (&Provider{}).Queries("storefront-zoo", "web")
	if r != `sum(rate(http_requests_total{namespace="storefront-zoo",pod=~"web-([a-z0-9]+-[a-z0-9]+|[0-9]+)"}[5m]))` ||
		b != "quantile_over_time(0.5, ("+r+")[1h:1m])" ||
		n != `max_over_time((sum(rate(http_requests_total{namespace="storefront-zoo",pod=~"web-([a-z0-9]+-[a-z0-9]+|[0-9]+)"}[1m])))[3m:30s])` {
		t.Fatalf("%s\n%s\n%s", r, b, n)
	}
}

// overload (zoo traffic-spike, web): a few liveness timeouts are not a wrong liveness probe
func TestProbesUnderOverload(t *testing.T) {
	s := sym("web")
	f := &fakeProm{probes: []prometheus.Sample{probe("web", "Liveness", "failed", 3), probe("web", "Liveness", "successful", 54),
		probe("web", "Readiness", "successful", 216), probe("web", "Readiness", "failed", 13)}}
	_ = (&Provider{Src: f}).Enrich(context.Background(), s)
	if strings.Contains(s.Annotations[AnnotationProbes], "liveness probe itself is wrong") {
		t.Fatalf("text %q", s.Annotations[AnnotationProbes])
	}
}

// the zoo's live negative case: cpu-stress right after traffic-spike — the spike's tail is still in the rate at the
// symptom start (×3.44), but the traffic is back to normal when the diagnosis runs → no suggestion, not a spike
func TestSpikeAlreadyOver(t *testing.T) {
	s := sym("api")
	_ = (&Provider{Src: &fakeProm{rate: v(1940), rateNow: v(4), baseline: v(564), replicas: v(2)}}).Enrich(context.Background(), s)
	l := s.Target.Labels
	if l[LabelLoadRatio] != "3.44" || l[LabelLoadRatioNow] != "0.00709" || l[LabelReplicasToFit] != "" {
		t.Fatalf("labels %v", l)
	}
	if !strings.Contains(s.Annotations[AnnotationLoad], "the surge is over") {
		t.Fatalf("text %q", s.Annotations[AnnotationLoad])
	}
}

func TestRisingNow(t *testing.T) {
	s := sym("web")
	_ = (&Provider{Src: &fakeProm{rate: v(492), rateNow: v(1470), baseline: v(349), replicas: v(2)}}).Enrich(context.Background(), s)
	if txt := s.Annotations[AnnotationLoad]; !strings.Contains(txt, "it is rising") || strings.Contains(txt, "not traffic_spike") {
		t.Fatalf("text %q", txt)
	}
}

func TestFlatCPUThrottling(t *testing.T) {
	s := sym("api")
	s.Kind = KindCPUThrottling
	_ = (&Provider{Src: &fakeProm{rate: v(3.99), baseline: v(4.03), replicas: v(2)}}).Enrich(context.Background(), s)
	if txt := s.Annotations[AnnotationLoad]; !strings.Contains(txt, "cpu_saturation, not traffic_spike") {
		t.Fatalf("text %q", txt)
	}
}

func ptr(x float64) *float64 { return &x }

// design §4.2「证据的时刻」: no probe failed before a pod-not-ready alert that fired seconds after the pod was
// created; by the diagnosis time the readiness probe has failed — the facts come from that later window.
func TestProbesAtDiagnosisWhenNoneFailedAtStart(t *testing.T) {
	s := sym("api")
	eval := start.Add(4 * time.Minute)
	s.Annotations = map[string]string{contract.AnnotationEvalAt: eval.Format(time.RFC3339)}
	f := &fakeProm{probes: []prometheus.Sample{probe("api", "Readiness", "successful", 0)},
		probesLater: []prometheus.Sample{probe("api", "Readiness", "failed", 38), probe("api", "Liveness", "successful", 20)}}
	if err := (&Provider{Src: f}).Enrich(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	if !f.at["probes"].Equal(eval) || s.Target.Labels[LabelReadinessFailed] != "38" {
		t.Fatalf("probes at %v, labels %v", f.at["probes"], s.Target.Labels)
	}
	if txt := s.Annotations[AnnotationProbes]; !strings.Contains(txt, "diagnosis time") || !strings.Contains(txt, eval.Format(time.RFC3339)) {
		t.Fatalf("text %q", txt)
	}
	// failures already at the start: the start window stays (rules keep their evidence)
	s2 := sym("api")
	s2.Annotations = map[string]string{contract.AnnotationEvalAt: eval.Format(time.RFC3339)}
	f2 := &fakeProm{probes: []prometheus.Sample{probe("api", "Liveness", "failed", 5)}, probesLater: []prometheus.Sample{probe("api", "Liveness", "failed", 50)}}
	_ = (&Provider{Src: f2}).Enrich(context.Background(), s2)
	if s2.Target.Labels[LabelLivenessFailed] != "5" {
		t.Fatalf("start window replaced: %v", s2.Target.Labels)
	}
}
