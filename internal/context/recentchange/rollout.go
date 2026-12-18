package recentchange

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strconv"
	"time"

	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

// Two fix parts on the recent-change side.
//
// A rollout whose pods never start (Provider.TemplateRollout, the origin part). The change is read from the
// running containers (kube_pod_container_info); a pod that never gets a container — Pending on a scheduling gate, a
// node selector nothing matches, a quota that refuses it — has none, and a rollout of such pods (with the old ones
// gone: a Recreate strategy, a scale-up) looked like "no new pods": no rollout, so a repository commit that caused it
// was "not followed by a rollout" and could not be the origin. With the switch the rollout is also read from the pod
// template: a ReplicaSet created in the lookback (Deployment / Argo Rollout: a new ReplicaSet is a new template, a
// scale or a pod restart makes none) or a StatefulSet update revision first seen in the lookback. When no container of
// the workload started in the lookback and such a template change exists, the change is "rollout" (contract.LabelChange):
// the template changed at that time and no pod of it runs. decide takes it as a rollout (Facts.Rollout), not as an
// image change (no rollback target).
//
// The baseline (recent_change.baseline_markers, workload_spec): a commit whose message carries one of the operator's
// markers declares that the system was put back to a known baseline then (a test bed's reset). The workload spec
// context finds the newest such commit before the symptom and writes how long before the symptom it was
// (labelBaselineLead); here the lookback is cut to it: a rollout or restart before the baseline is part of making the
// baseline, not a recent change. Without the label nothing changes.

// labelBaselineLead: workloadspec.LabelRepoBaselineLead (not imported: a test checks they agree).
const labelBaselineLead = "remedy_repo_baseline_lead"

// baselineLead: the time from the newest baseline commit to the symptom start, when the workload spec context found one.
func baselineLead(labels map[string]string) (time.Duration, bool) {
	v, ok := labels[labelBaselineLead]
	if !ok || v == "" {
		return 0, false
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return time.Duration(n) * time.Second, true
}

// BaselineLine: the text line for a lookback cut at the baseline.
func BaselineLine(lead time.Duration) string {
	return fmt.Sprintf("  baseline: the repository marks a reset to a known baseline %s before the symptom (a commit with a baseline marker): "+
		"changes before it are not recent changes.\n", lead.Round(time.Second))
}

// RevisionQuery: per update revision of a StatefulSet, the first time kube-state-metrics reported it in the lookback.
func RevisionQuery(namespace, name string, lookback time.Duration) string {
	return fmt.Sprintf(`min by (revision) (min_over_time(timestamp(kube_statefulset_status_update_revision{namespace=%q,statefulset=%q})[%s:1m]))`,
		namespace, name, promDuration(lookback))
}

// revisionGrace: a revision first seen this close to the start of the lookback window was there before it.
const revisionGrace = 2 * time.Minute

// templateRollout: c with the rollout facts read from the pod template (ReplicaSets and StatefulSet revisions); a
// change of kind none with a template change in the lookback becomes kind rollout.
func (p *Provider) templateRollout(ctx context.Context, ns, name string, at time.Time, lb time.Duration, c Change) (Change, error) {
	rs, err := p.rolloutSamples(ctx, RolloutQuery(ns, name), "replicaset", at)
	if err != nil {
		return Change{}, err
	}
	c.RolloutLeads, c.RolloutsSeen = rolloutLeads(rs, at, lb)
	// The revisions are read over the configured lookback even when lb is cut at a baseline: a revision is "first
	// seen" at the start of the window it is read over when it existed before, and revisionGrace drops those. Over a
	// window cut at the baseline that grace would also drop a revision created in the first minutes after the baseline
	// (and every one when the baseline is less than revisionGrace before the symptom); over the full lookback only a
	// revision there before it is dropped, and the cut is applied to the leads afterwards. No cut: lb = full, as before.
	full := p.lookback()
	if lb > full {
		full = lb
	}
	revs, err := p.rolloutSamples(ctx, RevisionQuery(ns, name, full), "revision", at)
	if err != nil {
		return Change{}, err
	}
	if leads, seen := revisionLeads(revs, at, full); seen {
		if lb < full {
			kept := leads[:0]
			for _, l := range leads {
				if l <= lb {
					kept = append(kept, l)
				}
			}
			leads = kept
		}
		c.RolloutsSeen = true
		c.RolloutLeads = append(c.RolloutLeads, leads...)
		sort.Slice(c.RolloutLeads, func(i, j int) bool { return c.RolloutLeads[i] < c.RolloutLeads[j] })
	}
	if c, err = p.withRevived(ctx, ns, name, at, lb, c); err != nil {
		return Change{}, err
	}
	if c.Kind == "none" && len(c.RolloutLeads) > 0 {
		lead := c.RolloutLeads[0]
		c.Kind, c.At, c.Lead = "rollout", at.Add(-lead), lead
		c.Note = ""
	}
	return c, nil
}

// revisionLeads: the update revisions first seen inside the lookback (not at its start), as leads; seen: there was a
// revision series at all.
func revisionLeads(samples []prometheus.Sample, at time.Time, lookback time.Duration) (leads []time.Duration, seen bool) {
	for _, s := range samples {
		if s.Labels["revision"] == "" || math.IsNaN(s.Value) || s.Value <= 0 {
			continue
		}
		seen = true
		l := at.Sub(time.Unix(int64(s.Value), 0))
		if l >= 0 && l < lookback-revisionGrace {
			leads = append(leads, l)
		}
	}
	return leads, seen
}
