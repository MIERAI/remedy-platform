package decide

import (
	"strconv"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// Facts: what the platform itself knows about changes around the symptom (context labels on the symptom's target;
// a missing context provider leaves the fact unknown = false).
type Facts struct {
	// Rollout: the recent-change context saw the target's pods replaced shortly before the symptom (image change
	// or restart: contract.LabelChange image | restart).
	Rollout bool
	// Drift: the drift check found objects of the namespace that differ from the repository and were written
	// shortly before (kube_state remedy_k8s_drift ≥ 1).
	Drift bool
}

// FactsOf reads the facts from the symptom target's labels.
func FactsOf(labels map[string]string) Facts {
	var f Facts
	switch labels[contract.LabelChange] {
	case "image", "restart":
		f.Rollout = true
	}
	if n, err := strconv.Atoi(labels[labelDrift]); err == nil && n >= 1 {
		f.Drift = true
	}
	return f
}

// originAllowed: an origin the facts do not rule out. gitops_change needs a recent rollout; out_of_band needs the
// drift check's finding — except where the drift check cannot see (inside the database, an object the repository
// does not declare).
func originAllowed(o Origin, w Where, f Facts) bool {
	switch o {
	case GitopsChange:
		return f.Rollout
	case OutOfBand:
		return f.Drift || w == DBInternal || w == StrayObject
	}
	return true
}

// Resolve: the conclusion's axes from the model's values, the category and the facts. A valid model Where is kept;
// otherwise the category's. The origin is the model's (else the category's) when the facts allow it, otherwise
// unknown; note then says why (English, for the reason / transcript).
func Resolve(category, where, origin string, f Facts) (a Axes, note string) {
	implied, _ := AxesOf(category)
	a.Where = implied.Where
	if ValidWhere(where) {
		a.Where = Where(where)
	}
	o := implied.Origin
	if ValidOrigin(origin) {
		o = Origin(origin)
	}
	switch {
	case o == "":
		a.Origin = UnknownO
	case !originAllowed(o, a.Where, f):
		a.Origin = UnknownO
		note = "origin " + string(o) + " is not supported by the platform's facts (needs " + map[Origin]string{
			GitopsChange: "a recent rollout", OutOfBand: "a drift finding"}[o] + "); taken as unknown"
	default:
		a.Origin = o
	}
	return a, note
}
