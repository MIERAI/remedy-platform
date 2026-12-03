package capture

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/port"
)

func copyDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	es, _ := os.ReadDir("testdata")
	for _, e := range es {
		b, _ := os.ReadFile(filepath.Join("testdata", e.Name()))
		if err := os.WriteFile(filepath.Join(dir, e.Name()), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// a second violation of the same kind (another value) and one of another kind.
func addCapture(t *testing.T, dir, name, at string, violations ...string) {
	t.Helper()
	b, _ := os.ReadFile(filepath.Join("testdata", "jobs.get-job-summary.20261130T150223.371Z.output-violation.3c2e16.json"))
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	m["at"] = at
	m["violations"] = violations
	b, _ = json.Marshal(m)
	if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestScan(t *testing.T) {
	dir := copyDir(t)
	addCapture(t, dir, "b.json", "2026-12-01T01:00:00Z", "success_rate=1.5 > 1")
	addCapture(t, dir, "c.json", "2026-12-01T02:00:00Z", "rows[3].rate=NaN", "status=未指定")
	_ = os.WriteFile(filepath.Join(dir, "junk.json"), []byte("{"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, ".partial.json.tmp"), []byte("{"), 0o644)
	s := New(dir)
	syms, err := s.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(syms) != 2 {
		t.Fatalf("want 2 symptoms (same signature merged), got %d", len(syms))
	}
	a := syms[0]
	if a.Kind != "output-violation" || a.Target.Kind != "factory-api" || a.Target.API != "jobs.get-job-summary" || a.Source != Name {
		t.Errorf("symptom: %+v", a)
	}
	if !a.StartsAt.Equal(time.Date(2026, 11, 30, 15, 2, 23, 0, time.UTC)) || a.Annotations["count"] != "2" || a.Annotations["violations"] != "success_rate > 1" {
		t.Errorf("first/count/signature: %v %v", a.StartsAt, a.Annotations)
	}
	var latest map[string]any
	if err := json.Unmarshal([]byte(a.Annotations["capture"]), &latest); err != nil || latest["schema"] != Schema || latest["at"] != "2026-12-01T01:00:00Z" {
		t.Errorf("annotation capture must be the latest capture's JSON: %v %v", err, latest["at"])
	}
	if strings.Contains(a.Annotations["capture"], "\n") {
		t.Error("capture annotation is not compact")
	}
	if a.Fingerprint != Fingerprint("jobs.get-job-summary", []string{"success_rate=9 > 1"}) || a.Fingerprint == syms[1].Fingerprint {
		t.Errorf("fingerprints: %s %s", a.Fingerprint, syms[1].Fingerprint)
	}
	if syms[1].Annotations["violations"] != "rows[].rate=NaN; status=未指定" {
		t.Errorf("signature: %q", syms[1].Annotations["violations"])
	}
	if _, ok := s.Skipped["junk.json"]; !ok || len(s.Skipped) != 1 {
		t.Errorf("skipped: %v", s.Skipped)
	}
}

func TestQuery(t *testing.T) {
	dir := copyDir(t)
	addCapture(t, dir, "b.json", "2026-12-08T01:00:00Z", "success_rate=1.5 > 1")
	s := New(dir)
	at := time.Date(2026, 12, 8, 2, 0, 0, 0, time.UTC)
	q := func(expr string) port.Result {
		t.Helper()
		r, err := s.Query(context.Background(), port.Query{Source: Name, Expr: expr, At: at})
		if err != nil {
			t.Fatalf("%s: %v", expr, err)
		}
		return r
	}
	for expr, want := range map[string]float64{
		"capture:count:jobs.get-job-summary":                      3,
		"capture:count:jobs.get-job-summary:7d":                   1,
		"capture:count:jobs.get-job-summary:8d":                   3,
		"capture:count:jobs.get-job-summary:8d:output-violation":  2,
		"capture:count:jobs.get-job-summary:8d:debug":             1,
		"capture:count:jobs.get-job-summary:1h:output-violation":  1,
		"capture:count:jobs.get-job-summary:30m:output-violation": 0,
		"capture:count:other.api:8d":                              0,
		"capture:count:jobs.get-job-summary::panic":               0,
	} {
		if r := q(expr); r.Value == nil || *r.Value != want {
			t.Errorf("%s = %v, want %v", expr, r.Value, want)
		}
	}
	r := q("capture:latest:jobs.get-job-summary:output-violation")
	if r.Value == nil || *r.Value != 3600 || r.Text != "b.json output-violation success_rate=1.5 > 1" {
		t.Errorf("latest: %v %q", r.Value, r.Text)
	}
	if r := q("capture:latest:nothing"); r.Value != nil {
		t.Errorf("latest of nothing has a value: %v", *r.Value)
	}
	for _, bad := range []string{"capture:sum:x", "capture:count", "prom:count:x", "capture:count:x:7w", "capture:count:x:1d:a:b"} {
		if _, err := s.Query(context.Background(), port.Query{Source: Name, Expr: bad, At: at}); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}

func TestSignature(t *testing.T) {
	for in, want := range map[string]string{
		"success_rate=1.25 > 1":    "success_rate > 1",
		`amount="-3" 不符合 非负十进制`:    "amount 不符合 非负十进制",
		"items[12].rate=-1 < 0":    "items[].rate < 0",
		"status=7 不是 JobStatus 的值": "status 不是 JobStatus 的值",
		"x=NaN":                    "x=NaN",
	} {
		if got := Signature([]string{in}); got != want {
			t.Errorf("%s → %q, want %q", in, got, want)
		}
	}
}
