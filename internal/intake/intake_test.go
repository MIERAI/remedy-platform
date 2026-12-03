package intake

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

func mapper(t *testing.T, dedupe string) *Mapper {
	t.Helper()
	m, err := NewMapper(MappingConfig{Dedupe: dedupe, Rules: []AlertRule{
		{Alert: "FactoryHotKeySkew", Kind: "hotkey-skew"},
		{Alert: "FactoryHotKeyLockWait", Kind: "hotkey-skew"},
		{Alert: "ErrorBudgetBurn", Match: map[string]string{"sli": ".*latency.*"}, Kind: "latency-burn"},
		{Alert: "ErrorBudgetBurn", Kind: "availability-burn"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestMapperKindAndTarget(t *testing.T) {
	m := mapper(t, "")
	cases := []struct {
		labels map[string]string
		kind   string
	}{
		{map[string]string{"alertname": "FactoryHotKeySkew", "api": "inventory.adjust-stock"}, "hotkey-skew"},
		{map[string]string{"alertname": "ErrorBudgetBurn", "sli": "http_latency"}, "latency-burn"},
		{map[string]string{"alertname": "ErrorBudgetBurn", "sli": "availability"}, "availability-burn"},
		{map[string]string{"alertname": "Watchdog"}, ""},
	}
	for _, c := range cases {
		if got := m.Kind(c.labels); got != c.kind {
			t.Errorf("%v: kind %q want %q", c.labels, got, c.kind)
		}
	}
	tg := m.Target(map[string]string{"api": "inventory.adjust-stock", "namespace": "remedy-lab", "service": "inventory"})
	if tg.Kind != "factory-api" || tg.API != "inventory.adjust-stock" || tg.Namespace != "remedy-lab" || tg.Name != "inventory" {
		t.Fatalf("target %+v", tg)
	}
	if k := m.Target(map[string]string{"namespace": "x"}).Kind; k != "k8s-workload" {
		t.Fatal(k)
	}
	if k := m.Target(nil).Kind; k != "generic" {
		t.Fatal(k)
	}
	if _, err := NewMapper(MappingConfig{Rules: []AlertRule{{Alert: "X", Kind: "k", Match: map[string]string{"a": "("}}}}); err == nil {
		t.Fatal("bad regexp accepted")
	}
	if _, err := NewMapper(MappingConfig{Dedupe: "nope"}); err == nil {
		t.Fatal("bad dedupe accepted")
	}
}

func TestFingerprintStableAndDedupe(t *testing.T) {
	start := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	skew := map[string]string{"alertname": "FactoryHotKeySkew", "api": "a.b", "namespace": "n"}
	wait := map[string]string{"alertname": "FactoryHotKeyLockWait", "api": "a.b", "namespace": "n"}

	m := mapper(t, DedupeAlert)
	s1, _ := m.Symptom("x", skew, nil, start, nil)
	s1b, _ := m.Symptom("x", skew, nil, start.Add(time.Hour), nil)
	s2, _ := m.Symptom("x", wait, nil, start, nil)
	if s1.Fingerprint != s1b.Fingerprint || s1.ID == s1b.ID {
		t.Fatal("fingerprint must be stable, id per occurrence")
	}
	if s1.Fingerprint == s2.Fingerprint || !strings.HasPrefix(s1.Fingerprint, "FactoryHotKeySkew/") {
		t.Fatalf("alert dedupe: %s %s", s1.Fingerprint, s2.Fingerprint)
	}
	m = mapper(t, DedupeKind)
	s1, _ = m.Symptom("x", skew, nil, start, nil)
	s2, _ = m.Symptom("x", wait, nil, start, nil)
	if s1.Fingerprint != s2.Fingerprint {
		t.Fatal("kind dedupe must merge")
	}
	// LockWait aggregates away namespace/service: same API → same incident
	bare, _ := m.Symptom("x", map[string]string{"alertname": "FactoryHotKeyLockWait", "api": "a.b"}, nil, start, nil)
	if bare.Fingerprint != s1.Fingerprint {
		t.Fatal("same API with and without namespace must merge")
	}
	// identity label slo separates SLOs on one target
	a, _ := m.Symptom("x", map[string]string{"alertname": "ErrorBudgetBurn", "namespace": "n", "slo": "a"}, nil, start, nil)
	b, _ := m.Symptom("x", map[string]string{"alertname": "ErrorBudgetBurn", "namespace": "n", "slo": "b"}, nil, start, nil)
	if a.Fingerprint == b.Fingerprint {
		t.Fatal("slo must be part of identity")
	}
	if s1.Schema != contract.SchemaSymptom || s1.Labels["alertname"] != "FactoryHotKeySkew" || s1.Summary == "" {
		t.Fatalf("symptom %+v", s1)
	}
}

type fakeQ map[string][]prometheus.Sample

func (f fakeQ) Vector(_ context.Context, expr string, _ time.Time) ([]prometheus.Sample, error) {
	if v, ok := f[expr]; ok {
		return v, nil
	}
	return nil, errors.New("unexpected query " + expr)
}

func TestAlertsScanner(t *testing.T) {
	active := time.Date(2026, 12, 15, 9, 50, 0, 0, time.UTC)
	q := fakeQ{
		`ALERTS{alertstate="firing"}`: {
			{Labels: map[string]string{"__name__": "ALERTS", "alertname": "FactoryHotKeySkew", "alertstate": "firing", "api": "inventory.adjust-stock", "namespace": "remedy-lab", "severity": "ticket"}, Value: 1},
			{Labels: map[string]string{"__name__": "ALERTS", "alertname": "ErrorBudgetBurn", "alertstate": "firing", "namespace": "n", "slo": "s", "long": "1h"}, Value: 1},
			{Labels: map[string]string{"__name__": "ALERTS", "alertname": "ErrorBudgetBurn", "alertstate": "firing", "namespace": "n", "slo": "s", "long": "6h"}, Value: 1},
			{Labels: map[string]string{"__name__": "ALERTS", "alertname": "Watchdog", "alertstate": "firing"}, Value: 1},
		},
		`ALERTS_FOR_STATE`: {
			{Labels: map[string]string{"__name__": "ALERTS_FOR_STATE", "alertname": "FactoryHotKeySkew", "api": "inventory.adjust-stock", "namespace": "remedy-lab", "severity": "ticket"}, Value: float64(active.Unix())},
			{Labels: map[string]string{"__name__": "ALERTS_FOR_STATE", "alertname": "ErrorBudgetBurn", "namespace": "n", "slo": "s", "long": "6h"}, Value: float64(active.Add(-time.Hour).Unix())},
		},
	}
	a := &Alerts{Q: q, Mapper: mapper(t, "")}
	now := time.Date(2026, 12, 15, 10, 5, 0, 0, time.UTC)
	ss, err := a.Scan(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	if len(ss) != 2 {
		t.Fatalf("want 2 symptoms (Watchdog ignored, burn windows merged), got %d: %+v", len(ss), ss)
	}
	for _, s := range ss {
		switch s.Kind {
		case "hotkey-skew":
			if !s.StartsAt.Equal(active) || s.Target.API != "inventory.adjust-stock" || s.Labels["alertstate"] != "" {
				t.Fatalf("hotkey symptom %+v", s)
			}
		case "availability-burn":
			if !s.StartsAt.Equal(active.Add(-time.Hour)) {
				t.Fatalf("burn should keep the earliest start: %v", s.StartsAt)
			}
		default:
			t.Fatalf("kind %s", s.Kind)
		}
	}
	// no ALERTS_FOR_STATE → StartsAt = now
	delete(q, "ALERTS_FOR_STATE")
	ss, err = a.Scan(context.Background(), now)
	if err != nil || len(ss) != 2 || !ss[0].StartsAt.Equal(now) {
		t.Fatalf("%v %+v", err, ss)
	}
	// selector
	a.Selector = `alertname=~"FactoryHotKey.*"`
	q[`ALERTS{alertstate="firing",alertname=~"FactoryHotKey.*"}`] = nil
	q[`ALERTS_FOR_STATE{alertname=~"FactoryHotKey.*"}`] = nil
	if ss, err = a.Scan(context.Background(), now); err != nil || len(ss) != 0 {
		t.Fatalf("%v %+v", err, ss)
	}
}

const amPayload = `{
  "version": "4", "status": "firing", "receiver": "remedy",
  "alerts": [
    {"status": "firing", "labels": {"alertname": "FactoryHotKeyLockWait", "api": "inventory.adjust-stock", "severity": "ticket"},
     "annotations": {"summary": "inventory.adjust-stock: 写入的 p99 超过 0.5s"}, "startsAt": "2026-12-15T09:50:00Z", "endsAt": "0001-01-01T00:00:00Z", "fingerprint": "abc"},
    {"status": "resolved", "labels": {"alertname": "FactoryHotKeySkew", "api": "inventory.adjust-stock"},
     "annotations": {}, "startsAt": "2026-12-15T09:00:00Z", "endsAt": "2026-12-15T10:00:00Z"},
    {"status": "firing", "labels": {"alertname": "Watchdog"}, "startsAt": "2026-12-15T09:00:00Z"}
  ]
}`

func TestWebhook(t *testing.T) {
	var got []contract.Symptom
	w := &Webhook{Mapper: mapper(t, ""), Sink: func(_ context.Context, ss []contract.Symptom) error { got = append(got, ss...); return nil }}
	rec := httptest.NewRecorder()
	w.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/alertmanager", bytes.NewBufferString(amPayload)))
	if rec.Code != 200 {
		t.Fatalf("code %d %s", rec.Code, rec.Body)
	}
	if len(got) != 2 {
		t.Fatalf("got %d symptoms", len(got))
	}
	if got[0].Summary != "inventory.adjust-stock: 写入的 p99 超过 0.5s" || got[0].EndsAt != nil || got[0].Source != "alertmanager" {
		t.Fatalf("firing %+v", got[0])
	}
	if got[1].EndsAt == nil || !got[1].EndsAt.Equal(time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("resolved %+v", got[1])
	}
	// same alert through the scanner and the webhook → same fingerprint
	sc, _ := mapper(t, "").Symptom("prometheus-alerts", map[string]string{"alertname": "FactoryHotKeyLockWait", "api": "inventory.adjust-stock", "severity": "ticket"}, nil, time.Now(), nil)
	if sc.Fingerprint != got[0].Fingerprint {
		t.Fatal("scanner and webhook fingerprints differ")
	}

	rec = httptest.NewRecorder()
	w.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/alertmanager", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatal(rec.Code)
	}
	rec = httptest.NewRecorder()
	w.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/alertmanager", strings.NewReader("{")))
	if rec.Code != http.StatusBadRequest {
		t.Fatal(rec.Code)
	}
	w.Sink = func(context.Context, []contract.Symptom) error { return errors.New("db down") }
	rec = httptest.NewRecorder()
	w.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/alertmanager", bytes.NewBufferString(amPayload)))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatal(rec.Code)
	}
}

type lister []contract.Target

func (l lister) ConcurrentAPIs(context.Context) ([]contract.Target, error) { return l, nil }

func TestReview(t *testing.T) {
	r := &Review{APIs: lister{{Kind: "factory-api", API: "inventory.consume-stock", Repo: "inventory"}}, Every: 7 * 24 * time.Hour}
	t0 := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	a, _ := r.Scan(context.Background(), t0)
	b, _ := r.Scan(context.Background(), t0.Add(time.Hour))
	c, _ := r.Scan(context.Background(), t0.Add(8*24*time.Hour))
	if len(a) != 1 || a[0].Kind != ReviewKind || a[0].Target.API != "inventory.consume-stock" {
		t.Fatalf("%+v", a)
	}
	if a[0].Fingerprint != b[0].Fingerprint || a[0].ID != b[0].ID {
		t.Fatal("same period must give the same symptom")
	}
	if a[0].Fingerprint == c[0].Fingerprint {
		t.Fatal("next period must give a new fingerprint")
	}
	if r.Complete() {
		t.Fatal("review is not a complete scanner")
	}
}
