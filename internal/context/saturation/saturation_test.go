package saturation

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

type fakeQ map[string][]prometheus.Sample // query prefix → samples

func (f fakeQ) Vector(_ context.Context, expr string, _ time.Time) ([]prometheus.Sample, error) {
	for k, v := range f {
		if strings.Contains(expr, k) {
			return v, nil
		}
	}
	return nil, nil
}

func pod(p string, v float64) prometheus.Sample {
	return prometheus.Sample{Labels: map[string]string{"pod": p}, Value: v}
}

func TestScan(t *testing.T) {
	q := fakeQ{
		"cfs_throttled":           {pod("mongodb-geo-6d4f8b7c9d-x2k4p", 0.82), pod("frontend-7f9c6d5b8a-abcde", 0.1)},
		"restarts_total":          {pod("mongodb-geo-6d4f8b7c9d-x2k4p", 2), pod("db-0", 0)},
		"last_terminated_reason":  {pod("cache-0", 1)},
		"working_set_bytes":       {pod("search-5c6d7e8f9a-zzzzz", 0.95)},
		"replicas_unavailable":    {{Labels: map[string]string{"deployment": "geo"}, Value: 1}},
		"kube_statefulset_status": nil,
	}
	fs, err := (&Scanner{Q: q}).Scan(context.Background(), "hotel", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, f := range fs {
		got[f.Workload] = f.Names()
	}
	want := map[string]string{"mongodb-geo": "cpu_throttled+restarts", "cache": "oom", "search": "memory_near", "geo": "not_ready"}
	if len(got) != len(want) {
		t.Fatalf("%v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: %q, want %q", k, got[k], v)
		}
	}
	// healthy namespace: nothing
	healthy := fakeQ{"cfs_throttled": {pod("frontend-7f9c6d5b8a-abcde", 0.1)}, "restarts_total": {pod("db-0", 0)}, "working_set_bytes": {pod("db-0", 0.4)}}
	if fs, _ := (&Scanner{Q: healthy}).Scan(context.Background(), "hotel", time.Now()); len(fs) != 0 {
		t.Fatalf("%+v", fs)
	}
	if _, err := (&Scanner{Q: q}).Scan(context.Background(), `x"}`, time.Now()); err == nil {
		t.Fatal("bad namespace accepted")
	}
}
