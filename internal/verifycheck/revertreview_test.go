package verifycheck

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

type reviewSrc struct {
	alerts  []prometheus.Sample
	trigger float64
	asked   []string
}

func (s *reviewSrc) Name() string { return "prometheus" }
func (s *reviewSrc) Query(_ context.Context, q port.Query) (port.Result, error) {
	s.asked = append(s.asked, q.Expr)
	return port.Result{Value: f(s.trigger)}, nil
}
func (s *reviewSrc) Vector(_ context.Context, expr string, _ time.Time) ([]prometheus.Sample, error) {
	s.asked = append(s.asked, expr)
	return s.alerts, nil
}

func TestReviewRevert(t *testing.T) {
	in := ReviewInput{Namespace: "shop", New: []string{"KubePodCrashLooping/db"}, Trigger: `max(ALERTS{alertname="DBDown"}) or vector(0)`,
		LiveAt: live, Settle: 5 * time.Minute}
	now := in.Due()
	for _, c := range []struct {
		name    string
		alerts  []prometheus.Sample
		trigger float64
		want    string
	}{
		{"persisted", []prometheus.Sample{alert("KubePodCrashLooping", "pod", "db-0")}, 0, contract.OutcomeRevertWrong},
		{"returned", nil, 1, contract.OutcomeRevertWrong},
		{"other alert only", []prometheus.Sample{alert("KubePodCrashLooping", "pod", "web-0")}, 0, contract.OutcomeRevertConfirmed},
		{"quiet", nil, 0, contract.OutcomeRevertConfirmed},
	} {
		src := &reviewSrc{alerts: c.alerts, trigger: c.trigger}
		r, err := ReviewRevert(context.Background(), src, in, now)
		if err != nil || r.Verdict != c.want {
			t.Errorf("%s: %+v %v", c.name, r, err)
		}
		if !strings.Contains(strings.Join(src.asked, "\n"), `namespace="shop"`) || !strings.Contains(src.asked[0], "[300s]") ||
			!strings.Contains(src.asked[1], "[600s:30s]") {
			t.Errorf("%s: asked %v", c.name, src.asked)
		}
	}
	if !in.Due().Equal(live.Add(10 * time.Minute)) {
		t.Fatal(in.Due())
	}
}

// Kept (the revert never went live): the fix stayed; the new alerts all stopped → wrong; one still firing →
// confirmed; the triggering alert is not asked.
func TestReviewRevertKept(t *testing.T) {
	in := ReviewInput{Namespace: "shop", New: []string{"KubePodCrashLooping/db"}, Trigger: `max(ALERTS{alertname="DBDown"}) or vector(0)`,
		LiveAt: live, Settle: 5 * time.Minute, Kept: true}
	for _, c := range []struct {
		name   string
		alerts []prometheus.Sample
		want   string
	}{
		{"cleared", nil, contract.OutcomeRevertWrong},
		{"other alert only", []prometheus.Sample{alert("KubePodCrashLooping", "pod", "web-0")}, contract.OutcomeRevertWrong},
		{"persisted", []prometheus.Sample{alert("KubePodCrashLooping", "pod", "db-0")}, contract.OutcomeRevertConfirmed},
	} {
		src := &reviewSrc{alerts: c.alerts, trigger: 1}
		r, err := ReviewRevert(context.Background(), src, in, in.Due())
		if err != nil || r.Verdict != c.want || r.Returned || len(src.asked) != 1 {
			t.Errorf("%s: %+v %v %v", c.name, r, err, src.asked)
		}
	}
	// nothing named: no alert query, never wrong
	in.New = nil
	if r, _ := ReviewRevert(context.Background(), &reviewSrc{}, in, in.Due()); r.Verdict != contract.OutcomeRevertConfirmed {
		t.Errorf("no new alerts: %+v", r)
	}
}
