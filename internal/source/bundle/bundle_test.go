package bundle

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/port"
)

func load(t *testing.T) *Bundle {
	t.Helper()
	b, err := Load("testdata/INC-1999.json")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestDataRule(t *testing.T) {
	for _, c := range []struct {
		id, cluster string
		ok          bool
	}{
		{"INC-1043", "k3s-lab", true},
		{"INC-0001", "k3s-lab", false},
		{"INC-0001", "", false},
		{"INC-1001", "gke-stg1", false},
		{"INC-1001", "projects/x/GKE_cluster", false},
		{"inc-1001", "", false},
	} {
		err := Allowed(c.id, c.cluster)
		if (err == nil) != c.ok {
			t.Errorf("Allowed(%q,%q) = %v, want ok=%v", c.id, c.cluster, err, c.ok)
		}
	}
}

func TestLoadRefusesCompanyBundlesWithoutReading(t *testing.T) {
	dir := t.TempDir()
	// A company bundle that cannot even be read: if LoadDir or Load opened it, they would fail with
	// a permission error rather than skip / ErrForbidden.
	company := filepath.Join(dir, "INC-0001.json")
	if err := os.WriteFile(company, []byte(`{"incident_id":"INC-0001","cluster":"gke-x"}`), 0o000); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(company); !errors.Is(err, ErrForbidden) {
		t.Fatalf("Load(INC-0001) = %v, want ErrForbidden", err)
	}
	// INC-1 file name but a GKE cluster inside → refused after reading.
	gke := filepath.Join(dir, "INC-1500.json")
	os.WriteFile(gke, []byte(`{"incident_id":"INC-1500","cluster":"gke-stg"}`), 0o644)
	if _, err := Load(gke); !errors.Is(err, ErrForbidden) {
		t.Fatalf("Load(gke) = %v, want ErrForbidden", err)
	}
	// Renamed company file (INC-1 name, INC-0 id inside) → refused.
	renamed := filepath.Join(dir, "INC-1501.json")
	os.WriteFile(renamed, []byte(`{"incident_id":"INC-0002","cluster":"k3s"}`), 0o644)
	if _, err := Load(renamed); !errors.Is(err, ErrForbidden) {
		t.Fatalf("Load(renamed) = %v, want ErrForbidden", err)
	}
	raw, _ := os.ReadFile("testdata/INC-1999.json")
	os.WriteFile(filepath.Join(dir, "INC-1999.json"), raw, 0o644)
	bs, err := LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(bs) != 1 || bs[0].ID != "INC-1999" {
		t.Fatalf("LoadDir = %d bundles, want only INC-1999", len(bs))
	}
}

func TestAnonymizedAndNoAnswer(t *testing.T) {
	b := load(t)
	if b.Truth().Category != "memory_leak" {
		t.Fatalf("truth = %+v", b.Truth())
	}
	ov := b.Overview()
	all := ov + strings.Join(b.LogLines(), "\n") + strings.Join(b.EventLines(), "\n")
	for _, k := range []string{"pod_snapshot[0].pod", "resources.containers.app.command", "pod_snapshot[0].node"} {
		r, err := b.Eval("k8s:" + k)
		if err != nil {
			t.Fatal(err)
		}
		all += r.Text
	}
	for _, leak := range []string{"leaky-cache", "faultlab", "labnode7", "memory_leak", "ground_truth", "injected", "fault-injection", "k3s-lab"} {
		if strings.Contains(all, leak) {
			t.Errorf("sanitized view leaks %q", leak)
		}
	}
	if !strings.Contains(all, AnonWorkload) {
		t.Errorf("expected anonymized workload name")
	}
	if _, err := b.Eval("k8s:ground_truth"); err == nil {
		t.Errorf("ground truth reachable")
	}
}

func TestRegistryOrgAnonymized(t *testing.T) {
	got := registryOrgRe.ReplaceAllString(`"ghcr.io/acme-internal-private/order-service:2.4.1" docker.io/library/eclipse-temurin:21`, "${1}org-1/")
	if got != `"ghcr.io/org-1/order-service:2.4.1" docker.io/org-1/eclipse-temurin:21` {
		t.Errorf("got %s", got)
	}
}

func TestQueries(t *testing.T) {
	b := load(t)
	src := b.Source()
	q := func(e string) port.Result {
		t.Helper()
		r, err := src.Query(context.Background(), port.Query{Source: "bundle", Expr: e})
		if err != nil {
			t.Fatalf("%s: %v", e, err)
		}
		return r
	}
	val := func(e string) float64 {
		t.Helper()
		r := q(e)
		if r.Value == nil {
			t.Fatalf("%s: no value (text %q)", e, r.Text)
		}
		return *r.Value
	}
	for e, want := range map[string]float64{
		"metric:jvm_heap_used:max":          5.2e8,
		"metric:jvm_heap_used:min":          1e8,
		"metric:jvm_heap_used:first":        1e8,
		"metric:jvm_heap_used:last":         5.2e8,
		"metric:jvm_heap_used:delta":        4.2e8,
		"metric:jvm_heap_used:avg":          3.04e8,
		"k8s:restart_count":                 4,
		"k8s:last_exit_code":                137,
		"k8s:limits.memory":                 512 << 20,
		"k8s:limits.cpu":                    0.5,
		"k8s:pod_snapshot[0].restart_count": 4,
		"logs:grep:OutOfMemoryError":        1,
		`logs:grep:"OutOfMemoryError"`:      1,
		"events:grep:'BackOff'":             1,
		"events:grep:BackOff":               1,
	} {
		if got := val(e); got < want*0.999 || got > want*1.001 {
			t.Errorf("%s = %v, want %v", e, got, want)
		}
	}
	if r := q("metric:process_cpu:max"); r.Series != 4 {
		t.Errorf("null points must be skipped: series=%d", r.Series)
	}
	if r := q("k8s:last_reason"); r.Text != "OOMKilled" {
		t.Errorf("last_reason = %q", r.Text)
	}
	if r := q("k8s:limits.memory"); r.Text != "512Mi" {
		t.Errorf("limits text = %q", r.Text)
	}
	if r := q("logs:grep:(?i)outofmemory"); !strings.Contains(r.Text, "Java heap space") {
		t.Errorf("first match = %q", r.Text)
	}
	if r := q("logs:grep:nothing-like-this"); *r.Value != 0 || r.Text != "" {
		t.Errorf("no-match = %+v", r)
	}
	if r := q("k8s:waiting_reason"); r.Text != "null" {
		t.Errorf("null field = %+v", r)
	}
	for _, bad := range []string{
		"metric:nope:max", "metric:jvm_heap_used:p99", "metric:jvm_heap_used",
		"k8s:pod_snapshot[3].restart_count", "k8s:nope", "k8s:pod_snapshot[0].nope",
		"logs:count", "logs:grep:(", "traces:x", "noprefix",
	} {
		if _, err := b.Eval(bad); err == nil {
			t.Errorf("%s: want error", bad)
		}
	}
}

func TestGrepTruncates(t *testing.T) {
	lines := []string{strings.Repeat("x", 500)}
	r, err := grep(lines, "x")
	if err != nil {
		t.Fatal(err)
	}
	if n := len([]rune(r.Text)); n > maxTextLen+1 {
		t.Errorf("first match not truncated: %d", n)
	}
}

func TestParseQuantity(t *testing.T) {
	for s, want := range map[string]float64{"512Mi": 512 << 20, "1Gi": 1 << 30, "40m": 0.04, "2": 2, "1.5": 1.5, "200Gi": 200 << 30} {
		if got, ok := ParseQuantity(s); !ok || got != want {
			t.Errorf("ParseQuantity(%s) = %v,%v", s, got, ok)
		}
	}
}
