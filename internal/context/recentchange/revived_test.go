package recentchange

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

// revivedProm: fakeProm plus the two replica-count queries of revived.go.
type revivedProm struct {
	fakeProm
	revived, handed []prometheus.Sample
	revErr          error
}

func (f *revivedProm) Vector(ctx context.Context, expr string, at time.Time) ([]prometheus.Sample, error) {
	switch {
	case strings.Contains(expr, "kube_replicaset_spec_replicas") && strings.Contains(expr, "== 0)["):
		f.asked = append(f.asked, expr)
		return f.revived, f.revErr
	case strings.Contains(expr, "kube_replicaset_spec_replicas") && strings.Contains(expr, "> 0)["):
		f.asked = append(f.asked, expr)
		return f.handed, nil
	}
	return f.fakeProm.Vector(ctx, expr, at)
}

func (f *revivedProm) askedReplicas() int {
	n := 0
	for _, q := range f.asked {
		if strings.Contains(q, "kube_replicaset_spec_replicas") {
			n++
		}
	}
	return n
}

// The reused ReplicaSet: a commit 36s before the symptom changes the template back to one the Deployment ran before;
// the controller scales that old ReplicaSet up again (pods start 33s before) and the current one down. Its creation
// time is outside the lookback, the other ReplicaSet was created an hour ago: without the switch no rollout follows the
// commit (gitops 0); with it the revival is the commit's rollout (gitops 1).
func reusedRS() *revivedProm {
	podStart := float64(start.Add(-33 * time.Second).Unix())
	return &revivedProm{
		fakeProm: fakeProm{
			current:     []prometheus.Sample{smp("api", "x/api:1", podStart)},
			window:      []prometheus.Sample{smp("api", "x/api:1", 1)},
			replicasets: []prometheus.Sample{rsAt("api-old", 48*time.Hour), rsAt("api-base", time.Hour)},
		},
		revived: []prometheus.Sample{rsAt("api-old", 35*time.Second)},
		handed:  []prometheus.Sample{rsAt("api-base", 34*time.Second)},
	}
}

func commitAt(s *contract.Symptom, lead string) {
	s.Target.Labels[contract.LabelRepoCommit] = "0123456789ab"
	s.Target.Labels[contract.LabelRepoCommitLead] = lead
	s.Target.Labels[contract.LabelRepoCommitPaths] = "containers[api].volumeMounts[data]"
}

func TestRevivedReplicaSet(t *testing.T) {
	for _, tmpl := range []bool{false, true} {
		f := reusedRS()
		off := sym()
		commitAt(&off, "36")
		p := New(f, 0)
		p.TemplateRollout = tmpl
		if err := p.Enrich(context.Background(), &off); err != nil {
			t.Fatal(err)
		}
		if off.Target.Labels[contract.LabelChangeGitops] != "0" || f.askedReplicas() != 0 {
			t.Fatalf("off (template %v): %v, asked %d", tmpl, off.Target.Labels, f.askedReplicas())
		}
		f = reusedRS()
		on := sym()
		commitAt(&on, "36")
		p = New(f, 0)
		p.TemplateRollout, p.RevivedReplicaSets = tmpl, true
		if err := p.Enrich(context.Background(), &on); err != nil {
			t.Fatal(err)
		}
		if on.Target.Labels[contract.LabelChangeGitops] != "1" || f.askedReplicas() != 2 {
			t.Fatalf("on (template %v): %v, asked %d", tmpl, on.Target.Labels, f.askedReplicas())
		}
		if txt := on.Annotations[contract.AnnotationRecentChange]; !strings.Contains(txt, "takes the origin as gitops_change") {
			t.Fatalf("text: %s", txt)
		}
		// everything but the gitops finding is as without the switch
		for k, v := range off.Target.Labels {
			if k != contract.LabelChangeGitops && on.Target.Labels[k] != v {
				t.Errorf("label %s: %q, off %q", k, on.Target.Labels[k], v)
			}
		}
	}
}

// A Deployment scaled to zero and back: its ReplicaSet had no replicas and has some now, but no other ReplicaSet handed
// over (none ran in the meantime): not a rollout. A handover long before the revival is not one either.
func TestRevivedNeedsHandover(t *testing.T) {
	for name, handed := range map[string][]prometheus.Sample{
		"no other":      nil,
		"long before":   {rsAt("api-base", 35*time.Second+handoverSlack+time.Minute)},
		"no replicaset": {{Labels: map[string]string{}, Value: float64(start.Unix())}},
		"within slack":  {rsAt("api-base", 35*time.Second+handoverSlack-time.Second)},
		"after revival": {rsAt("api-base", 10*time.Second)},
	} {
		got := revived([]prometheus.Sample{rsAt("api-old", 35*time.Second)}, handed, start, DefaultLookback)
		want := strings.HasPrefix(name, "within") || strings.HasPrefix(name, "after")
		if (len(got) == 1) != want {
			t.Errorf("%s: %v", name, got)
		}
	}
	// outside the lookback, or after the symptom start: not counted
	for _, l := range []time.Duration{-time.Second, DefaultLookback + time.Second} {
		if got := revived([]prometheus.Sample{rsAt("api-old", l)}, []prometheus.Sample{rsAt("api-base", 0)}, start, DefaultLookback); len(got) != 0 {
			t.Errorf("lead %s: %v", l, got)
		}
	}
	// nothing revived: the handover query is not asked
	f := reusedRS()
	f.revived = nil
	c, err := (&Provider{Src: f, RevivedReplicaSets: true}).find(context.Background(), "ns", "api", start, DefaultLookback)
	if err != nil || f.askedReplicas() != 1 || len(c.RolloutLeads) != 1 {
		t.Fatalf("%+v %v asked %d", c, err, f.askedReplicas())
	}
}

// A query error of the switch's queries is the provider's error (the orchestrator logs it and goes on).
func TestRevivedQueryError(t *testing.T) {
	f := reusedRS()
	f.revErr = errors.New("boom")
	if _, err := (&Provider{Src: f, RevivedReplicaSets: true}).find(context.Background(), "ns", "api", start, DefaultLookback); err == nil {
		t.Fatal("error swallowed")
	}
}

// The queries read only the target's ReplicaSets of its namespace, owned by it.
func TestRevivedQueries(t *testing.T) {
	for _, q := range []string{RevivedQuery("storefront-prod", "api", 2*time.Hour), HandedOverQuery("storefront-prod", "api", 2*time.Hour)} {
		for _, w := range []string{`namespace="storefront-prod",replicaset=~"api-[a-z0-9]+"`, `owner_name="api"`, "[2h:15s]"} {
			if !strings.Contains(q, w) {
				t.Errorf("%s lacks %s", q, w)
			}
		}
	}
}
