package verifycheck

import (
	"context"
	"regexp"
	"strconv"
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
			!strings.Contains(src.asked[1], "[300s:30s]") {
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

// timedTriggerSrc: the triggering alert fires over [on, off) (off zero = still firing); a max_over_time query answers 1
// when its window [at-w, at] overlaps that.
type timedTriggerSrc struct {
	on, off time.Time
	asked   []string
}

var rangeRe = regexp.MustCompile(`\[(\d+)s:30s\]`)

func (s *timedTriggerSrc) Name() string { return "prometheus" }
func (s *timedTriggerSrc) Query(_ context.Context, q port.Query) (port.Result, error) {
	s.asked = append(s.asked, q.Expr)
	m := rangeRe.FindStringSubmatch(q.Expr)
	if m == nil {
		return port.Result{Value: f(0)}, nil
	}
	n, _ := strconv.Atoi(m[1])
	start := q.At.Add(-time.Duration(n) * time.Second)
	if q.At.After(s.on) && (s.off.IsZero() || start.Before(s.off)) {
		return port.Result{Value: f(1)}, nil
	}
	return port.Result{Value: f(0)}, nil
}
func (s *timedTriggerSrc) Vector(context.Context, string, time.Time) ([]prometheus.Sample, error) {
	return nil, nil
}

// The original alert still clearing when the revert goes live is not "came back" (rr2-pg-on 2026-12-18: the crash
// alert fired until ~40 s after the revert, the database recovering from the right fix, and the review said
// symptom_returned). Only firing after the first settle period counts: re-raised, or never gone without the fix.
func TestReviewRevertTriggerAfterSettle(t *testing.T) {
	in := ReviewInput{Namespace: "shop", New: []string{"ErrorBudgetBurn/order-intake"}, Trigger: `max(ALERTS{alertname="DBDown"}) or vector(0)`,
		LiveAt: live, Settle: 3 * time.Minute}
	for _, c := range []struct {
		name    string
		on, off time.Time
		want    string
	}{
		{"still clearing at the revert", live.Add(-10 * time.Minute), live.Add(40 * time.Second), contract.OutcomeRevertConfirmed},
		{"cleared within the first settle", live.Add(-time.Minute), live.Add(3*time.Minute - time.Second), contract.OutcomeRevertConfirmed},
		{"re-raised after the settle", live.Add(4 * time.Minute), live.Add(5 * time.Minute), contract.OutcomeRevertWrong},
		{"never gone without the fix", live.Add(-10 * time.Minute), time.Time{}, contract.OutcomeRevertWrong},
	} {
		src := &timedTriggerSrc{on: c.on, off: c.off}
		r, err := ReviewRevert(context.Background(), src, in, in.Due())
		if err != nil || r.Verdict != c.want || r.Returned != (c.want == contract.OutcomeRevertWrong) {
			t.Errorf("%s: %+v %v (asked %v)", c.name, r, err, src.asked)
		}
	}
}
