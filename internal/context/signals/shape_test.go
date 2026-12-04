package signals

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

type shapeSrc struct {
	cpu         []float64
	queueNow    float64
	queueBefore float64
	at          time.Time
}

func (s shapeSrc) Vector(_ context.Context, expr string, at time.Time) ([]prometheus.Sample, error) {
	switch {
	case strings.Contains(expr, "container_cpu_usage_seconds_total"):
		var out []prometheus.Sample
		for i, v := range s.cpu {
			out = append(out, prometheus.Sample{Labels: map[string]string{"pod": string(rune('a' + i))}, Value: v})
		}
		return out, nil
	case strings.Contains(expr, "__name__"):
		v := s.queueNow
		if at.Before(s.at) {
			v = s.queueBefore
		}
		return []prometheus.Sample{{Labels: map[string]string{"__name__": "jobs_queue_depth"}, Value: v}}, nil
	}
	return nil, nil
}

func TestShape(t *testing.T) {
	at := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name       string
		src        shapeSrc
		hot, grows bool
	}{
		{"one hot pod", shapeSrc{cpu: []float64{0.9, 0.01, 0.02}, queueNow: 5, queueBefore: 5}, true, false},
		{"even load", shapeSrc{cpu: []float64{0.5, 0.6, 0.55}, queueNow: 5, queueBefore: 5}, false, false},
		{"backlog grows", shapeSrc{cpu: []float64{0.5, 0.6}, queueNow: 400, queueBefore: 20}, false, true},
		{"small backlog", shapeSrc{cpu: []float64{0.5, 0.6}, queueNow: 8, queueBefore: 1}, false, false},
	} {
		c.src.at = at
		sh, err := (&Provider{Src: c.src}).Shape(context.Background(), "shop", "worker", at)
		if err != nil {
			t.Fatal(err)
		}
		hot := sh.Skew != nil && *sh.Skew >= HotspotSkew
		if hot != c.hot || sh.BacklogGrows != c.grows {
			t.Errorf("%s: skew %v grows %v", c.name, sh.Skew, sh.BacklogGrows)
		}
		l := map[string]string{}
		sh.labels(l)
		if c.grows && (l[LabelBacklogGrowing] != "1" || l[LabelBacklogMetric] != "jobs_queue_depth") {
			t.Errorf("%s: labels %v", c.name, l)
		}
	}
}
