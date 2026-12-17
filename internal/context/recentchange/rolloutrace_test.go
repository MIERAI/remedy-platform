package recentchange

import (
	"context"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

// timedRS: a ReplicaSet series that Prometheus has from its first sample until it goes stale.
type timedRS struct {
	name         string
	created      time.Time
	first, stale time.Time // stale zero: never
}

// timedProm: fakeProm whose ReplicaSet answers depend on the query time (a series exists from its first sample on).
type timedProm struct {
	fakeProm
	rs   []timedRS
	rsAt []time.Time // the times the ReplicaSet query was asked at
}

func (f *timedProm) Vector(ctx context.Context, expr string, at time.Time) ([]prometheus.Sample, error) {
	if strings.HasPrefix(expr, "max by (replicaset)") {
		f.rsAt = append(f.rsAt, at)
		var out []prometheus.Sample
		for _, r := range f.rs {
			if !r.first.After(at) && (r.stale.IsZero() || at.Before(r.stale)) {
				out = append(out, prometheus.Sample{Labels: map[string]string{"replicaset": r.name}, Value: float64(r.created.Unix())})
			}
		}
		return out, nil
	}
	return f.fakeProm.Vector(ctx, expr, at)
}

// raceSymptom: the zoo case of 2026-12-16 — a commit 15 s before the symptom; the pods are older than the commit (a
// reset 107 s before, the image pull of the new pods is slow).
func raceSymptom() contract.Symptom {
	s := sym()
	s.Target.Labels = map[string]string{contract.LabelRepoCommit: "abcdef123456", contract.LabelRepoCommitLead: "15",
		contract.LabelRepoCommitSubject: "api: pull policy", contract.LabelRepoCommitFiles: "storefront/base/api.yaml"}
	return s
}

func raceProm(rs ...timedRS) *timedProm {
	podStart := float64(start.Add(-107 * time.Second).Unix())
	return &timedProm{fakeProm: fakeProm{
		current: []prometheus.Sample{smp("api", "ghcr.io/x/api:1", podStart)},
		window:  []prometheus.Sample{smp("api", "ghcr.io/x/api:1", 1)},
	}, rs: append([]timedRS{{name: "api-old", created: start.Add(-107 * time.Second), first: start.Add(-100 * time.Second)}}, rs...)}
}

func enrichAt(t *testing.T, f *timedProm, now time.Time) map[string]string {
	t.Helper()
	s := raceSymptom()
	p := New(f, 0)
	p.Now = func() time.Time { return now }
	if err := p.Enrich(context.Background(), &s); err != nil {
		t.Fatal(err)
	}
	return s.Target.Labels
}

// The new ReplicaSet was created 13 s before the symptom start, but its first sample lands 0.5 s after it (the
// symptom start is cut to the second; the scrape and the rule evaluation fell in the same second): the rollout after
// the commit is seen.
func TestRolloutSampledJustAfterStart(t *testing.T) {
	newRS := timedRS{name: "api-new", created: start.Add(-13 * time.Second), first: start.Add(500 * time.Millisecond)}
	f := raceProm(newRS)
	l := enrichAt(t, f, start.Add(10*time.Minute))
	if l[contract.LabelChangeGitops] != "1" {
		t.Fatalf("gitops %q, want 1: %v", l[contract.LabelChangeGitops], l)
	}
	if len(f.rsAt) != 2 || !f.rsAt[0].Equal(start) || !f.rsAt[1].Equal(start.Add(DefaultSettle)) {
		t.Errorf("ReplicaSet query times %v", f.rsAt)
	}
	// Diagnosed right at the symptom start (now = start): nothing later to ask, as before the fix.
	f = raceProm(newRS)
	if l := enrichAt(t, f, start); l[contract.LabelChangeGitops] != "0" || len(f.rsAt) != 1 {
		t.Fatalf("now = start: gitops %q, %d ReplicaSet queries", l[contract.LabelChangeGitops], len(f.rsAt))
	}
	// Diagnosed 2 s after the start: the later query is capped at now and still sees it.
	f = raceProm(newRS)
	if l := enrichAt(t, f, start.Add(2*time.Second)); l[contract.LabelChangeGitops] != "1" || !f.rsAt[1].Equal(start.Add(2*time.Second)) {
		t.Fatalf("now = start+2s: gitops %q, times %v", l[contract.LabelChangeGitops], f.rsAt)
	}
}

// A rollout after the symptom start — within the settle time or long after — changes nothing: the labels equal those
// of a query at the start alone. A series that goes stale within the settle time is kept.
func TestRolloutAfterStartUnchanged(t *testing.T) {
	base := enrichAt(t, raceProm(), start) // the query at the start only
	for _, c := range []struct {
		name string
		rs   timedRS
	}{
		{"created 1 s after the start", timedRS{name: "api-late", created: start.Add(time.Second), first: start.Add(1400 * time.Millisecond)}},
		{"created 30 s after the start", timedRS{name: "api-late", created: start.Add(30 * time.Second), first: start.Add(38 * time.Second)}},
		{"created 10 min after the start", timedRS{name: "api-late", created: start.Add(10 * time.Minute), first: start.Add(10*time.Minute + 8*time.Second)}},
	} {
		got := enrichAt(t, raceProm(c.rs), start.Add(time.Hour))
		if !maps.Equal(got, base) {
			t.Errorf("%s: labels %v, want %v", c.name, got, base)
		}
	}
	// the commit's own ReplicaSet, sampled before the start, goes stale during the settle time: still the rollout
	f := raceProm(timedRS{name: "api-new", created: start.Add(-13 * time.Second), first: start.Add(-5 * time.Second), stale: start.Add(20 * time.Second)})
	if l := enrichAt(t, f, start.Add(time.Hour)); l[contract.LabelChangeGitops] != "1" {
		t.Fatalf("stale within settle: %v", l)
	}
	// a second ReplicaSet created before the start but sampled only after it is a second change after the commit (the
	// ordering checks hold for the later-seen ReplicaSets too)
	f = raceProm(
		timedRS{name: "api-new", created: start.Add(-13 * time.Second), first: start.Add(-5 * time.Second)},
		timedRS{name: "api-newer", created: start.Add(-2 * time.Second), first: start.Add(400 * time.Millisecond)},
	)
	if l := enrichAt(t, f, start.Add(time.Hour)); l[contract.LabelChangeGitops] != "0" {
		t.Fatalf("second change after the commit: %v", l)
	}
}
