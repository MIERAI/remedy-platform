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
	imu.Lock()
	saved := dropped
	dropped = map[string]int64{}
	imu.Unlock()
	t.Cleanup(func() { imu.Lock(); dropped = saved; imu.Unlock() })
	for i := range internalKeysMax + 10 {
		external(map[string]string{"remedy.k" + strings.Repeat("x", i): "v"})
	}
	imu.Lock()
	n := len(dropped)
	imu.Unlock()
	if n > internalKeysMax+1 || metricOf(t, "_other") == 0 {
		t.Errorf("%d names counted, _other %d", n, metricOf(t, "_other"))
	}
}

func metricOf(t *testing.T, key string) int {
	t.Helper()
	var b strings.Builder
	if err := WriteInternalAnnotationMetrics(&b); err != nil {
		t.Fatal(err)
	}
	prefix := `remedy_intake_internal_annotations_dropped_total{key="` + key + `"} `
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
