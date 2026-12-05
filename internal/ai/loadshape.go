package ai

import (
	"strconv"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
)

// Load-shape facts the signals context writes (signals.Label*; not imported, like the drift labels).
const (
	labelLoadSkew       = "remedy_load_skew"
	labelBacklogGrowing = "remedy_backlog_growing"
	labelBacklogMetric  = "remedy_backlog_metric"
	labelReplicas       = "remedy_load_replicas"
	labelReplicasFit    = "remedy_load_replicas_suggested"
	hotspotSkew         = 3.0
)

// ReconcileLoad (heldout-v2 feedback): the load fixes follow the shape of the load, for rule and AI diagnoses alike.
//
//   - hotspot: one pod carries the load (per-pod CPU skew ≥ 3) — more replicas or more CPU per pod do not help; a
//     traffic_spike / cpu_saturation fix or mitigation is dropped, the incident is reported.
//   - backlog: a queue / backlog gauge of the workload grows — work arrives faster than it is processed; a CPU
//     set-resources fix becomes set-replicas (the suggested count for the observed load, else twice the current), the
//     category traffic_spike.
//
// true = changed.
func ReconcileLoad(d *contract.Diagnosis, s contract.Symptom) bool {
	c := d.Conclusion
	if c == nil || (c.Category != "traffic_spike" && c.Category != "cpu_saturation") {
		return false
	}
	l := s.Target.Labels
	if skew, err := strconv.ParseFloat(l[labelLoadSkew], 64); err == nil && skew >= hotspotSkew {
		if d.Fix == nil && d.Mitigation == nil {
			return false
		}
		d.Fix, d.Mitigation = nil, nil
		d.Reason = joinReason(d.Reason, i18n.T("ai.load-hotspot", l[labelLoadSkew]))
		return true
	}
	if l[labelBacklogGrowing] != "1" || d.Fix == nil || d.Fix.Op != "set-resources" {
		return false
	}
	n, _ := strconv.Atoi(l[labelReplicasFit])
	if cur, err := strconv.Atoi(l[labelReplicas]); n <= 0 && err == nil && cur > 0 {
		n = min(cur*2, 50)
	}
	cur, _ := strconv.Atoi(l[labelReplicas])
	if n <= 0 || n <= cur {
		d.Fix = nil
		d.Reason = joinReason(d.Reason, i18n.T("ai.load-backlog-norep", l[labelBacklogMetric]))
		return true
	}
	f, err := BuildFix("traffic_spike", "set-replicas", map[string]any{"replicas": float64(n)})
	if err != nil {
		d.Fix = nil
		d.Reason = joinReason(d.Reason, i18n.T("ai.load-backlog-norep", l[labelBacklogMetric]))
		return true
	}
	cc := *c
	cc.Category = "traffic_spike"
	cc.Layer, _ = LayerOf("traffic_spike")
	d.Conclusion, d.Fix = &cc, f
	d.Reason = joinReason(d.Reason, i18n.T("ai.load-backlog", l[labelBacklogMetric], n))
	return true
}
