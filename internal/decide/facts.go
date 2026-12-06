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
	// Repo: the repository fact (contract.LabelChangeGitops): RepoYes = a commit changed the target and a rollout
	// followed it within the lookback before the symptom; RepoNo = the repository was looked at and that does not
	// hold; RepoSilent = no repository fact.
	Repo RepoFact
}

// RepoFact: what the repository history says about a gitops change.
type RepoFact int

const (
	RepoSilent RepoFact = iota
	RepoNo
	RepoYes
)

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
	switch labels[contract.LabelChangeGitops] {
	case "1":
		f.Repo = RepoYes
	case "0":
		f.Repo = RepoNo
	}
	return f
}

// originAllowed: an origin the facts do not rule out. gitops_change needs a recent rollout and, when the repository
// was looked at, its finding; out_of_band needs the drift check's finding — except where the drift check cannot see
// (inside the database, an object the repository does not declare).
func originAllowed(o Origin, w Where, f Facts) bool {
	switch o {
	case GitopsChange:
		return f.Rollout && f.Repo != RepoNo
	case OutOfBand:
		return f.Drift || w == DBInternal || w == StrayObject
	}
	return true
}

// Resolve: the conclusion's axes from the model's values, the category and the facts. A valid model Where is kept;
// otherwise the category's. The origin is the platform's when the repository shows the change (RepoYes: a commit
// changed the target and a rollout followed it → gitops_change, whatever the model said); otherwise the model's
// (else the category's) when the facts allow it, else unknown — the model cannot raise it to gitops_change against
// the repository (RepoNo). note says why the model's origin was replaced (English, for the reason / transcript).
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
	case f.Repo == RepoYes && a.Where != NotAFault:
		a.Origin = GitopsChange
		if o != GitopsChange && o != "" {
			note = "origin " + string(o) + " replaced by gitops_change: a repository commit changed the target and a rollout followed it before the symptom"
		}
	case o == "":
		a.Origin = UnknownO
	case !originAllowed(o, a.Where, f):
		a.Origin = UnknownO
		note = "origin " + string(o) + " is not supported by the platform's facts (needs " + map[Origin]string{
			GitopsChange: "a recent rollout and a repository commit behind it", OutOfBand: "a drift finding"}[o] + "); taken as unknown"
	default:
		a.Origin = o
	}
	return a, note
}
