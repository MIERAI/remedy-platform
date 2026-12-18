package recentchange

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/context/workloadspec"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

// revProm: fakeProm plus the StatefulSet revision query.
type revProm struct {
	fakeProm
	revisions []prometheus.Sample
}

func (f *revProm) Vector(ctx context.Context, expr string, at time.Time) ([]prometheus.Sample, error) {
	if strings.HasPrefix(expr, "min by (revision)") {
		f.asked = append(f.asked, expr)
		return f.revisions, nil
	}
	return f.fakeProm.Vector(ctx, expr, at)
}

// commit labels: a commit 3 minutes before the symptom that changed the workload.
func withCommit(s *contract.Symptom) {
	s.Target.Labels[contract.LabelRepoCommit] = "0123456789ab"
	s.Target.Labels[contract.LabelRepoCommitLead] = "180"
	s.Target.Labels[contract.LabelRepoCommitPaths] = "schedulingGates,strategy"
}

// Pods that never get a container (gated, Pending): no kube_pod_container_info. Off: no rollout, the commit is not
// followed by one. On: the new ReplicaSet is the rollout; the commit is the repository finding.
func TestTemplateRolloutNoContainers(t *testing.T) {
	f := &revProm{fakeProm: fakeProm{replicasets: []prometheus.Sample{rsAt("api-abc", 150*time.Second)}}}
	off := sym()
	withCommit(&off)
	if err := New(f, 0).Enrich(context.Background(), &off); err != nil {
		t.Fatal(err)
	}
	if off.Target.Labels[contract.LabelChange] != "none" || off.Target.Labels[contract.LabelChangeGitops] != "0" {
		t.Fatalf("off: %v", off.Target.Labels)
	}
	for _, q := range f.asked {
		if strings.HasPrefix(q, "max by (replicaset)") || strings.HasPrefix(q, "min by (revision)") {
			t.Fatalf("off asked %s", q)
		}
	}
	on := sym()
	withCommit(&on)
	p := New(f, 0)
	p.TemplateRollout = true
	if err := p.Enrich(context.Background(), &on); err != nil {
		t.Fatal(err)
	}
	l := on.Target.Labels
	if l[contract.LabelChange] != "rollout" || l[contract.LabelChangeLead] != "150" || l[contract.LabelChangeGitops] != "1" {
		t.Fatalf("on: %v", l)
	}
	if txt := on.Annotations[contract.AnnotationRecentChange]; !strings.Contains(txt, "pod template changed") {
		t.Fatalf("text: %s", txt)
	}
	if fx := axisrules.FactsOf(l); !fx.Rollout || fx.ImageChanged || fx.Repo != axisrules.RepoYes {
		t.Fatalf("decide: %+v", fx)
	}
}

// Negative: no template change in the lookback → still none, and the commit is still not followed by a rollout.
func TestTemplateRolloutNothingNew(t *testing.T) {
	old := float64(start.Add(-48 * time.Hour).Unix())
	f := &revProm{fakeProm: fakeProm{
		current:     []prometheus.Sample{smp("api", "x/api:1", old)},
		window:      []prometheus.Sample{smp("api", "x/api:1", 1)},
		replicasets: []prometheus.Sample{{Labels: map[string]string{"replicaset": "api-old"}, Value: old}},
	}, revisions: []prometheus.Sample{{Labels: map[string]string{"revision": "r1"}, Value: float64(start.Add(-2*time.Hour + 30*time.Second).Unix())}}}
	s := sym()
	withCommit(&s)
	p := New(f, 0)
	p.TemplateRollout = true
	if err := p.Enrich(context.Background(), &s); err != nil {
		t.Fatal(err)
	}
	if s.Target.Labels[contract.LabelChange] != "none" || s.Target.Labels[contract.LabelChangeGitops] != "0" {
		t.Fatalf("labels: %v", s.Target.Labels)
	}
}

// A StatefulSet's new update revision is its rollout.
func TestTemplateRolloutStatefulSetRevision(t *testing.T) {
	f := &revProm{revisions: []prometheus.Sample{
		{Labels: map[string]string{"revision": "db-1"}, Value: float64(start.Add(-2*time.Hour + 20*time.Second).Unix())}, // there before
		{Labels: map[string]string{"revision": "db-2"}, Value: float64(start.Add(-140 * time.Second).Unix())},
	}}
	c, err := (&Provider{Src: f, TemplateRollout: true}).find(context.Background(), "ns", "db", start, DefaultLookback)
	if err != nil {
		t.Fatal(err)
	}
	if c.Kind != "rollout" || c.Lead != 140*time.Second || !c.RolloutsSeen || len(c.RolloutLeads) != 1 {
		t.Fatalf("%+v", c)
	}
}

// The baseline cuts the lookback: a restart before it is no recent change, and the label names agree.
func TestBaselineCutsLookback(t *testing.T) {
	if labelBaselineLead != workloadspec.LabelRepoBaselineLead {
		t.Fatal("label names differ")
	}
	restart := float64(start.Add(-10 * time.Minute).Unix())
	f := &fakeProm{current: []prometheus.Sample{smp("api", "x/api:1", restart)}, window: []prometheus.Sample{smp("api", "x/api:1", 1)}}
	s := sym()
	if err := New(f, 0).Enrich(context.Background(), &s); err != nil || s.Target.Labels[contract.LabelChange] != "restart" {
		t.Fatalf("no baseline: %v %v", err, s.Target.Labels)
	}
	s = sym()
	s.Target.Labels[labelBaselineLead] = "300" // the baseline 5 minutes before the symptom, after the restart
	if err := New(f, 0).Enrich(context.Background(), &s); err != nil {
		t.Fatal(err)
	}
	if s.Target.Labels[contract.LabelChange] != "none" || !strings.Contains(s.Annotations[contract.AnnotationRecentChange], "baseline:") {
		t.Fatalf("baseline: %v %s", s.Target.Labels, s.Annotations[contract.AnnotationRecentChange])
	}
	// a restart after the baseline is still a recent change
	s = sym()
	s.Target.Labels[labelBaselineLead] = "900"
	if err := New(f, 0).Enrich(context.Background(), &s); err != nil || s.Target.Labels[contract.LabelChange] != "restart" {
		t.Fatalf("after the baseline: %v %v", err, s.Target.Labels)
	}
}

// A StatefulSet revision created shortly after the baseline is a rollout: the revisions are read over the configured
// lookback, so the grace for "there before the window" does not eat the first minutes after the baseline; one before
// the baseline is not a recent change.
func TestTemplateRolloutRevisionAfterBaseline(t *testing.T) {
	f := &revProm{revisions: []prometheus.Sample{
		{Labels: map[string]string{"revision": "db-1"}, Value: float64(start.Add(-10 * time.Minute).Unix())}, // the previous run's, before the baseline
		{Labels: map[string]string{"revision": "db-2"}, Value: float64(start.Add(-4 * time.Minute).Unix())},  // after the baseline (5m)
	}}
	p := &Provider{Src: f, TemplateRollout: true}
	lb := p.LookbackFor(map[string]string{labelBaselineLead: "300"})
	if lb != 5*time.Minute {
		t.Fatalf("lookback %s", lb)
	}
	c, err := p.FindWithin(context.Background(), "ns", "db", start, lb)
	if err != nil {
		t.Fatal(err)
	}
	if c.Kind != "rollout" || c.Lead != 4*time.Minute || len(c.RolloutLeads) != 1 {
		t.Fatalf("%+v", c)
	}
	if q := f.asked[len(f.asked)-1]; !strings.Contains(q, "[2h:1m]") {
		t.Errorf("revisions read over %q, want the configured lookback", q)
	}
	// the baseline after both: none
	c, err = p.FindWithin(context.Background(), "ns", "db", start, p.LookbackFor(map[string]string{labelBaselineLead: "180"}))
	if err != nil || c.Kind != "none" {
		t.Fatalf("%+v %v", c, err)
	}
	// no baseline: the lookback and the query as before
	if lb := p.LookbackFor(nil); lb != DefaultLookback {
		t.Fatalf("lookback %s", lb)
	}
}
