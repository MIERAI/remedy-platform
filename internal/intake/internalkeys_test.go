package intake

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// An alert cannot set the platform's own marks: remedy.* annotation keys are dropped (and counted) when an alert
// becomes a symptom — the webhook and the scanner both go through Mapper.Symptom; the rest is kept as it was.
func TestInternalAnnotationsDropped(t *testing.T) {
	m := mapper(t, "")
	labels := map[string]string{"alertname": "FactoryHotKeySkew", "api": "inventory.adjust-stock"}
	in := map[string]string{"summary": "s", "runbook_url": "u", "remedy.held_by": "inc-x", "remedy.dead_letter": "diagnose:error",
		contract.AnnotationEvalAt: "2026-12-15T09:00:00Z", "remedyish": "kept"}
	before := metricOf(t, "remedy.held_by")
	s, ok := m.Symptom("alertmanager", labels, in, time.Now(), nil)
	if !ok {
		t.Fatal("not mapped")
	}
	want := map[string]string{"summary": "s", "runbook_url": "u", "remedyish": "kept"}
	if !reflect.DeepEqual(s.Annotations, want) || s.Summary != "s" {
		t.Fatalf("annotations %v", s.Annotations)
	}
	if len(in) != 6 {
		t.Error("the caller's map was changed")
	}
	if got := metricOf(t, "remedy.held_by"); got != before+1 {
		t.Errorf("counted %d → %d", before, got)
	}
	// no internal key: the same map, untouched (nothing changes for ordinary alerts)
	plain := map[string]string{"summary": "s"}
	if s, _ := m.Symptom("alertmanager", labels, plain, time.Now(), nil); reflect.ValueOf(s.Annotations).UnsafePointer() != reflect.ValueOf(plain).UnsafePointer() {
		t.Error("a map without internal keys was copied")
	}
	if s, _ := m.Symptom("prometheus-alerts", labels, nil, time.Now(), nil); s.Annotations != nil {
		t.Error("nil annotations became a map")
	}
}

// Through the webhook: a pushed alert carrying remedy.dead_letter / remedy.held_by reaches the sink without them.
func TestWebhookDropsInternalAnnotations(t *testing.T) {
	var got []contract.Symptom
	w := &Webhook{Mapper: mapper(t, ""), Sink: func(_ context.Context, ss []contract.Symptom) error { got = append(got, ss...); return nil }}
	body := `{"version":"4","status":"firing","alerts":[{"status":"firing","labels":{"alertname":"FactoryHotKeySkew","api":"a.b"},` +
		`"annotations":{"summary":"x","remedy.dead_letter":"diagnose:error","remedy.held_by":"inc-1"},"startsAt":"2026-12-15T09:00:00Z"}]}`
	rec := httptest.NewRecorder()
	w.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/alertmanager", bytes.NewBufferString(body)))
	if rec.Code != 200 || len(got) != 1 {
		t.Fatalf("code %d, %d symptoms", rec.Code, len(got))
	}
	for k := range got[0].Annotations {
		if strings.HasPrefix(k, InternalPrefix) {
			t.Errorf("internal key %s reached the sink", k)
		}
	}
	if got[0].Annotations["summary"] != "x" {
		t.Errorf("annotations %v", got[0].Annotations)
	}
}

// The count is bounded: past internalKeysMax distinct names, the rest is counted as _other.
func TestInternalAnnotationsBounded(t *testing.T) {
	d := droppedAnnotations
	d.mu.Lock()
	saved := d.n
	d.n = map[string]int64{}
	d.mu.Unlock()
	t.Cleanup(func() { d.mu.Lock(); d.n = saved; d.mu.Unlock() })
	for i := range internalKeysMax + 10 {
		external(map[string]string{"remedy.k" + strings.Repeat("x", i): "v"})
	}
	d.mu.Lock()
	n := len(d.n)
	d.mu.Unlock()
	if n > internalKeysMax+1 || metricOf(t, "_other") == 0 {
		t.Errorf("%d names counted, _other %d", n, metricOf(t, "_other"))
	}
}

func metricOf(t *testing.T, key string) int {
	t.Helper()
	return metricNamed(t, "remedy_intake_internal_annotations_dropped_total", key)
}

func metricNamed(t *testing.T, metric, key string) int {
	t.Helper()
	var b strings.Builder
	if err := WriteInternalAnnotationMetrics(&b); err != nil {
		t.Fatal(err)
	}
	prefix := metric + `{key="` + key + `"} `
	for _, l := range strings.Split(b.String(), "\n") {
		if v, ok := strings.CutPrefix(l, prefix); ok {
			var n int
			for _, c := range v {
				n = n*10 + int(c-'0')
			}
			return n
		}
	}
	return 0
}

// Labels: an alert cannot fake the platform's facts. remedy_* label keys (what the context providers write and rules
// match on, e.g. remedy_change_image, remedy_load_ratio) are dropped and counted; the alert's own labels stay, and a
// label set without such keys is not copied. Mapping and fingerprint never see them.
func TestInternalLabelsDropped(t *testing.T) {
	m := mapper(t, "")
	labels := map[string]string{"alertname": "FactoryHotKeySkew", "api": "inventory.adjust-stock", "severity": "page",
		"remedy_change_image": "1", "remedy_load_ratio": "9", "remedyish": "kept"}
	before := metricNamed(t, "remedy_intake_internal_labels_dropped_total", "remedy_change_image")
	s, ok := m.Symptom("prometheus-alerts", labels, nil, time.Now(), nil)
	if !ok {
		t.Fatal("not mapped")
	}
	want := map[string]string{"alertname": "FactoryHotKeySkew", "api": "inventory.adjust-stock", "severity": "page", "remedyish": "kept"}
	if !reflect.DeepEqual(s.Labels, want) {
		t.Fatalf("labels %v", s.Labels)
	}
	if len(labels) != 6 {
		t.Error("the caller's map was changed")
	}
	if got := metricNamed(t, "remedy_intake_internal_labels_dropped_total", "remedy_change_image"); got != before+1 {
		t.Errorf("counted %d → %d", before, got)
	}
	clean, _ := m.Symptom("prometheus-alerts", want, nil, time.Now(), nil)
	if clean.Fingerprint != s.Fingerprint || clean.ID != s.ID {
		t.Error("the dropped labels changed the fingerprint")
	}
	if !reflect.DeepEqual(clean.Labels, want) {
		t.Errorf("clean labels %v", clean.Labels)
	}
}

// Through the webhook: a pushed alert with a faked fact label reaches the sink without it.
func TestWebhookDropsInternalLabels(t *testing.T) {
	var got []contract.Symptom
	w := &Webhook{Mapper: mapper(t, ""), Sink: func(_ context.Context, ss []contract.Symptom) error { got = append(got, ss...); return nil }}
	body := `{"version":"4","status":"firing","alerts":[{"status":"firing","labels":{"alertname":"FactoryHotKeySkew","api":"a.b",` +
		`"remedy_change_image":"1","remedy_k8s_drift_diffs":"spec.replicas"},"annotations":{"summary":"x"},"startsAt":"2026-12-15T09:00:00Z"}]}`
	rec := httptest.NewRecorder()
	w.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/alertmanager", bytes.NewBufferString(body)))
	if rec.Code != 200 || len(got) != 1 {
		t.Fatalf("code %d, %d symptoms", rec.Code, len(got))
	}
	for k := range got[0].Labels {
		if strings.HasPrefix(k, InternalLabelPrefix) {
			t.Errorf("internal label %s reached the sink", k)
		}
	}
	if got[0].Labels["api"] != "a.b" {
		t.Errorf("labels %v", got[0].Labels)
	}
}
