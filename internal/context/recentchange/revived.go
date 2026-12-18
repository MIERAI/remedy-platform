package recentchange

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"sort"
	"time"

	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

// Revived ReplicaSets (recent_change.revived_replicasets, Provider.RevivedReplicaSets; default off).
//
// A Deployment keeps its old ReplicaSets (revisionHistoryLimit). A rollout to a pod template the Deployment has run
// before — a revert, a commit that puts a field back to an earlier value, the same change applied again — creates no
// ReplicaSet: the controller scales the old one up again. Its creation time (kube_replicaset_created, RolloutQuery) is
// the first time that template ran, often outside the lookback or long before the commit, so the rollout of the commit
// was not seen ("no rollout of the workload followed it") and a repository commit that caused the fault could not be
// the origin. Seen in the fault zoo: the same fault commit on a cluster that had run it before reuses the ReplicaSet
// of the earlier run, and the gitops finding flips to "0" on every second run.
//
// With the switch the rollout is also read from the ReplicaSets' replica counts (two more read-only queries per
// workload looked at): a ReplicaSet of the workload that has replicas now and had none at some time in the lookback
// was scaled up again — its revival is a rollout at the last time it still had none, when another ReplicaSet of the
// same workload handed over to it (had replicas at that time or later, and has none now). A Deployment scaled to zero
// and back (no other ReplicaSet ran) is not a revival. The revival's lead joins Change.RolloutLeads; everything
// downstream (GitopsFact, the sync window, the "changed more than once" rule) reads it as it reads a creation.

// revivedStep: the subquery resolution of the replica-count queries (about a scrape interval).
const revivedStep = 15 * time.Second

// handoverSlack: how much earlier than the revival the other ReplicaSet may have had its last replicas (a Recreate
// strategy scales the old one down first; the revival then follows it after the old pods are gone).
const handoverSlack = 2 * time.Minute

func rsSelector(namespace, name string) string {
	return fmt.Sprintf(`namespace=%q,replicaset=~%q`, namespace, regexp.QuoteMeta(name)+"-[a-z0-9]+")
}

func rsOwner(namespace, name string) string {
	return fmt.Sprintf(`kube_replicaset_owner{namespace=%q,owner_kind=~"Deployment|Rollout",owner_name=%q}`, namespace, name)
}

// RevivedQuery: per ReplicaSet of the target that has replicas now, the last time in the lookback it had none.
func RevivedQuery(namespace, name string, lookback time.Duration) string {
	sel := rsSelector(namespace, name)
	return fmt.Sprintf(`max by (replicaset) (max_over_time(timestamp(kube_replicaset_spec_replicas{%s} == 0)[%s:%s]) and on(namespace, replicaset) (kube_replicaset_spec_replicas{%s} > 0) and on(namespace, replicaset) %s)`,
		sel, promDuration(lookback), revivedStepText, sel, rsOwner(namespace, name))
}

// HandedOverQuery: per ReplicaSet of the target that has no replicas now, the last time in the lookback it had some.
func HandedOverQuery(namespace, name string, lookback time.Duration) string {
	sel := rsSelector(namespace, name)
	return fmt.Sprintf(`max by (replicaset) (max_over_time(timestamp(kube_replicaset_spec_replicas{%s} > 0)[%s:%s]) and on(namespace, replicaset) (kube_replicaset_spec_replicas{%s} == 0) and on(namespace, replicaset) %s)`,
		sel, promDuration(lookback), revivedStepText, sel, rsOwner(namespace, name))
}

var revivedStepText = fmt.Sprintf("%ds", int(revivedStep/time.Second))

// revivedLeads: the leads (symptom start − revival) of the target's ReplicaSets that were scaled up again in the
// lookback while another of its ReplicaSets handed over to them. Two queries; an error of either is returned.
func (p *Provider) revivedLeads(ctx context.Context, ns, name string, at time.Time, lb time.Duration) ([]time.Duration, error) {
	rev, err := p.Src.Vector(ctx, RevivedQuery(ns, name, lb), at)
	if err != nil {
		return nil, err
	}
	if len(rev) == 0 {
		return nil, nil
	}
	off, err := p.Src.Vector(ctx, HandedOverQuery(ns, name, lb), at)
	if err != nil {
		return nil, err
	}
	return revived(rev, off, at, lb), nil
}

// revived: see revivedLeads (the samples of RevivedQuery and HandedOverQuery).
func revived(rev, off []prometheus.Sample, at time.Time, lb time.Duration) []time.Duration {
	var handed []time.Time
	for _, s := range off {
		if s.Labels["replicaset"] == "" || math.IsNaN(s.Value) || s.Value <= 0 {
			continue
		}
		handed = append(handed, time.Unix(int64(s.Value), 0))
	}
	var leads []time.Duration
	for _, s := range rev {
		if s.Labels["replicaset"] == "" || math.IsNaN(s.Value) || s.Value <= 0 {
			continue
		}
		t := time.Unix(int64(s.Value), 0)
		l := at.Sub(t)
		if l < 0 || l > lb {
			continue
		}
		for _, h := range handed {
			if !h.Before(t.Add(-handoverSlack)) {
				leads = append(leads, l)
				break
			}
		}
	}
	return leads
}

// withRevived: c with the revived ReplicaSets' leads added to its rollout leads (sorted, smallest first).
func (p *Provider) withRevived(ctx context.Context, ns, name string, at time.Time, lb time.Duration, c Change) (Change, error) {
	if !p.RevivedReplicaSets {
		return c, nil
	}
	leads, err := p.revivedLeads(ctx, ns, name, at, lb)
	if err != nil || len(leads) == 0 {
		return c, err
	}
	c.RolloutsSeen = true
	c.RolloutLeads = append(append([]time.Duration(nil), c.RolloutLeads...), leads...)
	sort.Slice(c.RolloutLeads, func(i, j int) bool { return c.RolloutLeads[i] < c.RolloutLeads[j] })
	return c, nil
}
