package axisrules

import (
	"regexp"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
)

// The upstream revert (action_policy.revert_upstream, Fixes.RevertUpstream; default off): when the culprit is a
// workload the alerting one depends on, and the platform's own facts show that workload's repository commit followed
// by its rollout before the symptom, revert-change may undo that commit — the fix then carries fields kind / name and
// the proposal targets that workload (propose.ChangedTarget), in the symptom's namespace and repository. Only the
// platform's facts enable it: the dependency localization's suspect with its change finding (deploc labels), or the
// upstream facts' list of workloads with a commit and a rollout (upstream labels). A model naming a culprit only picks
// which of those facts is read; without facts for that object nothing changes.

// Labels read here (deploc.LabelSuspect / LabelChange / LabelPaths; not imported: deploc imports this package; a test
// in deploc checks the stage's labels are read).
const (
	labelDeplocSuspect = "remedy_deploc_suspect"
	labelDeplocChange  = "remedy_deploc_change"
	labelDeplocPaths   = "remedy_deploc_paths"
)

// upstreamKinds: the kinds a revert-change may be redirected to (a workload the gitops plugin resolves).
var upstreamKinds = map[string]bool{"Deployment": true, "StatefulSet": true, "DaemonSet": true}

var objNameRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// UpstreamKind: kind is one a revert-change may be redirected to.
func UpstreamKind(kind string) bool { return upstreamKinds[kind] }

// FactsOfUpstream: the platform's facts about the workload culprit names ("<Kind>/<namespace>/<name>") when it is
// another workload of the target's namespace with a repository commit and a rollout after it before the symptom
// (labels of the target: the localization's suspect, else the upstream facts). The facts are those a target with its
// own commit gets (Rollout, RepoYes, the commit's field paths when known); kind and name are the workload's. ok false:
// not a workload, another namespace (never across namespaces), the target itself, or no such fact for it.
func FactsOfUpstream(target contract.Target, culprit string) (f Facts, kind, name string, ok bool) {
	parts := strings.Split(culprit, "/")
	if len(parts) != 3 || !upstreamKinds[parts[0]] || parts[1] == "" || parts[1] != target.Namespace ||
		!objNameRe.MatchString(parts[2]) || parts[2] == target.Name {
		return Facts{}, "", "", false
	}
	kind, name = parts[0], parts[2]
	l := target.Labels
	paths := ""
	switch {
	case l[labelDeplocSuspect] == kind+"/"+name && l[labelDeplocChange] == "1":
		paths = l[labelDeplocPaths]
	case l[labelUpstream] != "" && l[labelUpstream] != "none" && hasName(l[labelUpstream], name):
		paths = l[labelUpstreamPaths] // written only when exactly one workload had the change: this one
	default:
		return Facts{}, "", "", false
	}
	f = Facts{Rollout: true, Repo: RepoYes}
	if paths != "" && !strings.HasSuffix(paths, "…") {
		f.CommitPaths = strings.Split(paths, ",")
	}
	return f, kind, name, true
}

func hasName(joined, name string) bool {
	for _, n := range strings.Split(joined, "+") {
		if n == name {
			return true
		}
	}
	return false
}

// UpstreamRevertFix: the revert-change of the upstream workload's commit (the gitops plugin finds the commit in that
// workload's history).
func UpstreamRevertFix(kind, name string) *contract.FixSpec {
	return &contract.FixSpec{Plugin: "gitops", Op: decide.OpRevertChange, Fields: map[string]any{"kind": kind, "name": name}}
}

// DecideUpstream: Decide over the upstream workload's facts (FactsOfUpstream); the decision's fix, when it is a
// revert, is redirected to that workload. in.Facts must be those facts (with the switches). ok false: not a revert
// (the caller then decides on the target's own facts, as without the switch).
func DecideUpstream(in Input, kind, name string) (decide.Decision, bool) {
	dec := Decide(in)
	if dec.Kind != decide.Revert || dec.Fix == nil {
		return dec, false
	}
	dec.Fix = UpstreamRevertFix(kind, name)
	return dec, true
}
