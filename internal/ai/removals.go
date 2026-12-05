package ai

import "github.com/MIERAI/remedy-platform/internal/contract"

const labelDriftUndeclared = "remedy_k8s_drift_undeclared"

// ResyncRemovals: a resync of the one drifted object whose drift includes fields the repository does not declare
// (kube_state: remedy_k8s_drift_undeclared) must remove them explicitly — a server-side-apply sync keeps fields
// another manager owns. The fix gets fields.remove (the gitops plugin then marks the object for a replacing sync,
// and verification checks the fields are gone). Rule and AI fixes alike; true = changed.
func ResyncRemovals(d *contract.Diagnosis, s contract.Symptom) bool {
	f := d.Fix
	l := s.Target.Labels
	if f == nil || f.Op != "resync" || l[labelDriftUndeclared] == "" {
		return false
	}
	if f.Fields["kind"] != l[labelDriftKind] || f.Fields["name"] != l[labelDriftName] {
		return false
	}
	fs := make(map[string]any, len(f.Fields)+1)
	for k, v := range f.Fields {
		fs[k] = v
	}
	fs["remove"] = l[labelDriftUndeclared]
	cp := *f
	cp.Fields = fs
	d.Fix = &cp
	return true
}
