package axisrules

import (
	"github.com/MIERAI/remedy-platform/internal/decide"
	"strconv"
	"strings"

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
	// DriftOnTarget: Drift, and one of the drifted objects is the target workload itself (or the target is not
	// known): the live workload differs from the repository.
	DriftOnTarget bool
	// ImageChanged: the recent change of the target is a change of its image (contract.LabelChange image): a version
	// to roll back to exists. Without it a gitops fault of an image place came in by another field (an
	// imagePullPolicy, a pull secret): the rollback mitigation has nothing to go back to, the revert does.
	ImageChanged bool
	// PodMutated: pods of the target run an image other than their ReplicaSet's template (kube_state
	// remedy_k8s_pod_mutated ≥ 1): changed in place, whatever rolled out and whatever the repository says.
	PodMutated bool
	// CommitPaths: the workload fields the repository commit changed (contract.LabelRepoCommitPaths); nil = not known
	// (no paths recorded, or the list was cut).
	CommitPaths []string
	// CommitOthers: other objects the commit changed that a revert of the workload would also have to undo (a Secret,
	// a NetworkPolicy, another workload); empty while CommitPaths is known = a single-workload change. Only meaningful
	// with CommitPaths.
	CommitOthers []string
	// ConfigRefs: whether a ConfigMap / Secret the target references was written outside the repository after the
	// repository commit (recentchange.LabelConfigRefsChanged, written only with recent_change.config_refs and a RepoYes
	// finding). ConfigRefsUnchecked (no label) = the check is off: everything as before.
	ConfigRefs ConfigRefFact
	// DriftRestored: the kube_state context saw a drift in the namespace shortly before (a recent drift finding) on an
	// object that matches the repository again now (kubestate LabelDriftRestored ≥ 1; written only with
	// fixes_2026_12_14.drift_memory): a drift fact that existed for this fault even though this snapshot no longer
	// shows it (re-applied by a resync for another incident while the pods still crash).
	DriftRestored bool
	// FailingContainers: the target's containers (and init containers) that are waiting, crash-looping, restarting or
	// not ready, by name (kubestate LabelFailingContainers, written only with fixes_2026_12_14.container_scope; "none"
	// = known, none failing). Read only with Fixes.ContainerScope; without the label nil = not known.
	FailingContainers []string
	// fx: the switches the facts are read under (WithFixes; zero = off).
	fx Fixes
	// Upstream / UpstreamPaths (fixes_2026_12_14.upstream_facts; upstream.LabelChange): a workload the target depends on had a
	// repository commit followed by its rollout before the symptom, and that commit's field paths (nil = not known).
	// Without the label (the switch off) false: everything as before.
	Upstream      bool
	UpstreamPaths []string
}

// labelUpstream / labelUpstreamPaths: upstream.LabelChange / LabelPaths (not imported; a test checks they agree).
const (
	labelUpstream      = "remedy_change_upstream"
	labelUpstreamPaths = "remedy_change_upstream_paths"
)

// targetRollout: what a gitops_change origin of the target itself needs (originAllowed without the commit's fields).
func (f Facts) targetRollout() bool { return f.Rollout && f.Repo != RepoNo && !f.PodMutated }

// upstreamOnly: a gitops_change origin can rest only on an upstream workload's commit (Facts.Upstream), not on the
// target's own: the target has no rollout backed by its repository. A revert of the target would undo the wrong
// workload's history, so Decide does not revert then.
func (f Facts) upstreamOnly() bool { return f.Upstream && !f.targetRollout() }

// upstreamNever: places an upstream workload's commit cannot be the origin of (inside the database, an undeclared object,
// cluster-level admission objects, Kubernetes system components).
var upstreamNever = map[decide.Where]bool{decide.DBInternal: true, decide.StrayObject: true, decide.Admission: true, decide.NodeComponent: true}

// upstreamFits: the upstream commit can be the origin of a fault of place w (a place no workload commit causes never;
// without the commit's paths, or for a place without a field surface, anything fits).
func (f Facts) upstreamFits(w decide.Where) bool {
	if !f.Upstream || upstreamNever[w] {
		return false
	}
	surface, ok := f.surface(w)
	if !ok || len(f.UpstreamPaths) == 0 {
		return true
	}
	for _, p := range f.UpstreamPaths {
		if f.fits(w, p, surface, false) {
			return true
		}
	}
	return false
}

// ConfigRefFact: the referenced-configuration check (Facts.ConfigRefs).
type ConfigRefFact int

const (
	ConfigRefsUnchecked ConfigRefFact = iota // the check did not run (off, or no repository finding)
	ConfigRefsClean                          // every reference checked: none was written after the commit
	ConfigRefsChanged                        // one was written (or created) after the commit
	ConfigRefsUnknown                        // not confirmed: references not known, or one without data
)

// labelConfigRefsChanged: recentchange.LabelConfigRefsChanged (not imported: decide does not depend on context
// providers; a test checks the two agree).
const labelConfigRefsChanged = "remedy_change_config_refs"

// configNotFromRepo: the referenced-configuration check ran and did not confirm that the configuration the target
// reads is what the repository commit left: a commit and the rollout after it are then not enough to take the origin
// as gitops_change.
func (f Facts) configNotFromRepo() bool {
	return f.ConfigRefs == ConfigRefsChanged || f.ConfigRefs == ConfigRefsUnknown
}

// RepoFact: what the repository history says about a gitops change.
type RepoFact int

const (
	RepoSilent RepoFact = iota
	RepoNo
	RepoYes
)

// FactsOf reads the facts from the symptom target's labels.
func FactsOf(labels map[string]string) Facts { return FactsOfTarget("", labels) }

// FactsOfTarget: FactsOf for the target workload called name ("" = not known).
func FactsOfTarget(name string, labels map[string]string) Facts {
	var f Facts
	switch labels[contract.LabelChange] {
	case "image", "restart", "rollout": // rollout: only with fixes_2026_12_14.origin (a new template, no new pod yet)
		f.Rollout = true
	}
	f.ImageChanged = labels[contract.LabelChange] == "image"
	if n, err := strconv.Atoi(labels[labelDrift]); err == nil && n >= 1 {
		f.Drift = true
		f.DriftOnTarget = name == ""
		for _, o := range strings.Split(labels[labelDriftObjects], "+") {
			if _, n, ok := strings.Cut(o, "/"); ok && n == name && name != "" {
				f.DriftOnTarget = true
			}
		}
	}
	if n, err := strconv.Atoi(labels[labelDriftRestored]); err == nil && n >= 1 {
		f.DriftRestored = true
	}
	if n, err := strconv.Atoi(labels[labelPodMutated]); err == nil && n >= 1 {
		f.PodMutated = true
	}
	if p := labels[contract.LabelRepoCommitPaths]; p != "" && !strings.HasSuffix(p, "…") {
		f.CommitPaths = strings.Split(p, ",")
		if o := labels[contract.LabelRepoCommitOthers]; o != "" {
			f.CommitOthers = strings.Split(o, ",")
		}
	}
	switch labels[contract.LabelChangeGitops] {
	case "1":
		f.Repo = RepoYes
	case "0":
		f.Repo = RepoNo
	}
	if v := labels[labelUpstream]; v != "" && v != "none" {
		f.Upstream = true
		if p := labels[labelUpstreamPaths]; p != "" && !strings.HasSuffix(p, "…") {
			f.UpstreamPaths = strings.Split(p, ",")
		}
	}
	if v := labels[labelFailingContainers]; v != "" && v != "none" {
		f.FailingContainers = strings.Split(v, "+")
	}
	if v, ok := labels[labelConfigRefsChanged]; ok {
		switch v {
		case "0":
			f.ConfigRefs = ConfigRefsClean
		case "1":
			f.ConfigRefs = ConfigRefsChanged
		default:
			f.ConfigRefs = ConfigRefsUnknown
		}
	}
	return f
}

// Resolution: the conclusion's axes with where they came from.
type Resolution struct {
	decide.Axes
	// Note: why the model's origin was replaced or is not backed (English, for the reason / transcript); "" = nothing
	// to say.
	Note string
	// Source: where the origin comes from — "model" (the model's value, or the category's when the model gave none:
	// "category"), "repo" (the repository commit and the rollout after it), "drift" (a live object differs from the
	// repository), "facts" (the model's value is not supported by the platform's facts: unknown).
	Source string
	// Unverified: the model's origin stands, but the platform's checks cannot see this kind of fault (the drift check
	// does not compare these fields): kept, not confirmed.
	Unverified bool
	// ConfigRefs: the origin is unknown because the referenced-configuration check (Facts.ConfigRefs) did not confirm
	// that the configuration the target reads is the repository commit's (only with recent_change.config_refs).
	ConfigRefs bool
}

// Origin sources.
const (
	SourceModel    = "model"
	SourceCategory = "category"
	SourceRepo     = "repo"
	SourceDrift    = "drift"
	SourceFacts    = "facts"
)

// driftBlind: where the drift check compares nothing at all (inside the database, objects the repository does not
// declare; admission policies and webhooks, cluster-level objects the drift check does not compare — vocabulary v0.2
// only; node / control-plane components — vocabulary v0.3 only): an out_of_band origin there needs no drift finding.
var driftBlind = map[decide.Where]bool{decide.DBInternal: true, decide.StrayObject: true, decide.Admission: true, decide.NodeComponent: true}

// driftPartial: where a live edit can be a field the drift check does not compare (a credential in a Secret or the
// database, a network object, a downstream service, env values, volumes, args, taints): the model's out_of_band
// stands without a drift finding, marked unverified. A field the check covers (image, resources, probes, replicas,
// selectors) is never in this list's reach: a live edit of it shows as drift.
var driftPartial = map[decide.Where]bool{decide.Credentials: true, decide.Network: true, decide.Dependency: true, decide.StartupConfig: true, decide.RuntimeConfig: true, decide.Scheduling: true}

// originAllowed: an origin the facts do not rule out. gitops_change needs a recent rollout and, when the repository
// was looked at, its finding (and a commit whose fields the where could come from, and pods that are what their
// ReplicaSet says); out_of_band needs the drift check's finding — except where the drift check cannot see
// (inside the database, an object the repository does not declare); unverified: where it sees only some fields.
func originAllowed(o decide.Origin, w decide.Where, f Facts) (ok, unverified bool) {
	switch o {
	case decide.GitopsChange:
		return (f.targetRollout() && (f.Repo != RepoYes || f.commitFits(w))) || (f.upstreamOnly() && f.upstreamFits(w)), false
	case decide.OutOfBand:
		if f.Drift || f.DriftRestored || driftBlind[w] {
			return true, false
		}
		return driftPartial[w], driftPartial[w]
	}
	return true, false
}

// Resolve: see ResolveFull; the axes and the note.
func Resolve(category, where, origin string, f Facts) (a decide.Axes, note string) {
	r := ResolveFull(category, where, origin, f)
	return r.Axes, r.Note
}

// ResolveFull: the conclusion's axes from the model's values, the category and the facts. A valid model Where is
// kept; otherwise the category's. The origin, in this order:
//  1. a live object of the target differs from the repository (drift) while a commit also changed it: out_of_band —
//     the live difference is what is wrong now, the commit was put back or overwritten by hand;
//  2. the repository shows the change (RepoYes: a commit changed the target, a rollout of it followed, the commit's
//     fields are ones this where can come from, the pods are what their template says): gitops_change, whatever the
//     model said;
//  3. otherwise the model's (else the category's) when the facts allow it, else unknown — the model cannot raise it
//     to gitops_change against the repository (RepoNo), and not against pods changed in place.
//
// With the referenced-configuration check (recent_change.config_refs) a repository finding whose check found a
// ConfigMap / Secret of the target written after the commit, or could not confirm none was, is not taken as the
// origin (step 2 does not apply) and the origin is unknown, whatever the model said: the commit came before the symptom,
// but what the pods read may have been changed around the repository. Without the check (no label) nothing changes.
// With fixes_2026_12_14.origin (Facts.WithFixes) that happens only when the commit can explain the place (commitFits):
// otherwise the commit is not a repository finding for this place and step 3 decides.
func ResolveFull(category, where, origin string, f Facts) Resolution {
	return ResolveFullIn(decide.VocabV1, category, where, origin, f)
}

// ResolveFullIn: ResolveFull with the model's where checked against vocabulary v (VocabV1 = ResolveFull).
func ResolveFullIn(v decide.Vocab, category, where, origin string, f Facts) Resolution {
	implied, _ := AxesOf(category)
	r := Resolution{Source: SourceCategory}
	r.Where = implied.Where
	if v.ValidWhere(where) {
		r.Where = decide.Where(where)
	}
	o := implied.Origin
	if decide.ValidOrigin(origin) {
		o, r.Source = decide.Origin(origin), SourceModel
	}
	switch {
	case f.Repo == RepoYes && f.DriftOnTarget && r.Where != decide.NotAFault:
		r.Origin, r.Source = decide.OutOfBand, SourceDrift
		if o != decide.OutOfBand && o != "" {
			r.Note = "origin " + string(o) + " replaced by out_of_band: a live object of the target differs from the repository, which takes priority over the repository commit"
		}
	case f.Repo == RepoYes && r.Where != decide.NotAFault && f.configNotFromRepo() && (!f.fx.Origin || f.commitFits(r.Where)):
		r.Origin, r.Source, r.ConfigRefs = decide.UnknownO, SourceFacts, true
		r.Note = "origin taken as unknown: a repository commit changed the target and a rollout followed it, but a ConfigMap / Secret the target references was written after the commit, or that could not be ruled out"
		if o != "" {
			r.Note = "origin " + string(o) + " not taken: " + r.Note[len("origin taken as unknown: "):] + "; taken as unknown"
		}
	case f.Repo == RepoYes && r.Where != decide.NotAFault && !f.PodMutated && f.commitFits(r.Where):
		r.Origin, r.Source = decide.GitopsChange, SourceRepo
		if o != decide.GitopsChange && o != "" {
			r.Note = "origin " + string(o) + " replaced by gitops_change: a repository commit changed the target and a rollout followed it before the symptom"
		}
	case o == "":
		r.Origin = decide.UnknownO
	default:
		ok, unverified := originAllowed(o, r.Where, f)
		switch {
		case !ok:
			r.Origin, r.Source = decide.UnknownO, SourceFacts
			r.Note = "origin " + string(o) + " is not supported by the platform's facts (needs " + map[decide.Origin]string{
				decide.GitopsChange: "a recent rollout and a repository commit behind it, changing fields this kind of fault can come from, on pods that run their template's image",
				decide.OutOfBand:    "a drift finding"}[o] + "); taken as unknown"
		case unverified:
			r.Origin, r.Unverified = o, true
			r.Note = "origin " + string(o) + " kept from the model, unverified: the drift check does not compare this kind of field"
		default:
			r.Origin = o
			if o == decide.GitopsChange && f.upstreamOnly() {
				r.Note = "origin gitops_change kept from the model: a workload the target depends on had a repository commit followed by its rollout before the symptom (not the target itself)"
			}
		}
	}
	return r
}

// commitFits: the repository commit (RepoYes) changed something the fault's place can come from. A place a workload
// commit cannot cause (inside the database, a downstream service, an undeclared object) never fits; without the
// commit's field paths, or for a place without a field surface, anything fits.
func (f Facts) commitFits(w decide.Where) bool {
	if neverFromWorkloadCommit[w] {
		return false
	}
	surface, ok := f.surface(w)
	if !ok || len(f.CommitPaths) == 0 {
		return true
	}
	for _, p := range f.CommitPaths {
		if f.fits(w, p, surface, true) {
			return true
		}
	}
	return false
}

// neverFromWorkloadCommit: where the cause is outside what a commit to the workload's manifest changes.
var neverFromWorkloadCommit = map[decide.Where]bool{decide.DBInternal: true, decide.Dependency: true, decide.StrayObject: true}

// fixSurface: the workload fields (heads of the paths gitops.FieldPaths writes, without the container) each place can
// come from — what a fix of that place edits.
var fixSurface = map[decide.Where][]string{
	decide.StartupConfig: {"env", "envFrom", "args", "command", "volumeMounts", "volumes", "securityContext", "workingDir", "serviceAccountName"},
	decide.RuntimeConfig: {"env", "envFrom", "args", "command", "volumeMounts", "volumes", "ports"},
	decide.Credentials:   {"env", "envFrom", "volumes", "volumeMounts"},
	decide.Resources:     {"resources"},
	decide.Probe:         {"livenessProbe", "readinessProbe", "startupProbe"},
	decide.Scheduling:    {"nodeSelector", "affinity", "tolerations", "topologySpreadConstraints", "priorityClassName", "schedulerName", "resources", "volumes", "replicas"},
	decide.Image:         {"image", "imagePullPolicy", "imagePullSecrets", "command", "args"},
	decide.Code:          {"image"},
	decide.Capacity:      {"replicas", "resources"},
	decide.Observability: {"ports", "template.metadata", "env", "args"},
	decide.Network:       {"ports", "template.metadata", "hostNetwork", "dnsPolicy", "dnsConfig"},
}

// FixSurface: the workload fields a fix of place w edits (a copy; nil = the place has no field surface). The gitops
// plugin's partial revert (design §6.16) keeps the commit's changes outside it.
func FixSurface(w decide.Where) []string { return append([]string(nil), fixSurface[w]...) }

// PathFits: whether a changed field path (gitops.FieldPaths) is in a surface (a FixSurface list).
func PathFits(path string, surface []string) bool { return pathFits(path, surface) }

// FaultRelated: whether a changed field path is in the fix surface of any place (a field some fault can come from:
// resources, probes, env, volumes, scheduling, image, ports, ...). The partial revert keeps only changes for which
// this is false; a whole container added or removed, "…" and "(object)" are always fault related.
func FaultRelated(path string) bool {
	for _, surface := range fixSurface {
		if pathFits(path, surface) {
			return true
		}
	}
	return false
}

// pathFits: a changed path is in the surface. A whole container added or removed fits every place (Facts.fits narrows
// that with Fixes.ContainerScope).
func pathFits(path string, surface []string) bool {
	rest := path
	if strings.HasPrefix(path, "containers[") || strings.HasPrefix(path, "initContainers[") {
		end := strings.Index(path, "]")
		if end < 0 {
			return true
		}
		rest = strings.TrimPrefix(path[end+1:], ".")
		if rest == "" {
			return true
		}
	}
	if path == "…" || path == "(object)" {
		return true
	}
	for _, h := range surface {
		if rest == h || strings.HasPrefix(rest, h+".") || strings.HasPrefix(rest, h+"[") {
			return true
		}
	}
	return false
}

// WhereOfDrift: the place a drift finding is about, from the drift check's diff text (kube_state label
// remedy_k8s_drift_diffs: "replicas 0 (desired 2)", "container web image A (desired B)", "container api limits.cpu …",
// "container api readinessProbe path …", "nodeSelector …", "selector …"). The first recognised diff decides; "" when
// none is.
func WhereOfDrift(diffs string) decide.Where {
	for _, d := range strings.Split(diffs, ";") {
		d = strings.TrimSpace(d)
		switch {
		case strings.HasPrefix(d, "replicas"):
			return decide.Capacity
		case strings.HasPrefix(d, "nodeSelector"), strings.HasPrefix(d, "affinity"), strings.HasPrefix(d, "tolerations"):
			return decide.Scheduling
		case strings.HasPrefix(d, "selector"), strings.HasPrefix(d, "port "):
			return decide.Network
		case strings.HasPrefix(d, "container "):
			f := strings.Fields(d)
			if len(f) < 3 {
				continue
			}
			switch {
			case f[2] == "image":
				return decide.Image
			case strings.HasPrefix(f[2], "limits.") || strings.HasPrefix(f[2], "requests."):
				return decide.Resources
			case strings.Contains(f[2], "Probe"):
				return decide.Probe
			case f[2] == "env":
				return decide.RuntimeConfig
			}
		}
	}
	return ""
}

// WhereOfDriftIn: the place a drift finding is about under vocabulary v. VocabV1: WhereOfDrift, unchanged. VocabV02:
// the one table (driftTable) the platform and the scorer share (taxonomy contract §5.4 / §10 item 4): the platform's
// structured reading of each diff (first recognised diff decides) with the fields WhereOfDrift did not know (args /
// command, envFrom, volumes, ConfigMap / Secret references), then, for a diff in no known shape, the scorer's keyword
// reading over the whole text.
func WhereOfDriftIn(v decide.Vocab, diffs string) decide.Where {
	if !v.On() {
		return WhereOfDrift(diffs)
	}
	return WhereOfDriftV2(diffs)
}

// WhereOfDriftV2: the shared drift table (WhereOfDriftIn with VocabV02); the scorer's taxonomy-v2 reading calls it.
func WhereOfDriftV2(diffs string) decide.Where {
	for _, d := range strings.Split(diffs, ";") {
		if w := driftItemWhere(strings.TrimSpace(d)); w != "" {
			return w
		}
	}
	low := strings.ToLower(diffs)
	for _, r := range driftKeywords {
		for _, k := range r.keys {
			if strings.Contains(low, k) {
				return r.where
			}
		}
	}
	return ""
}

// driftItemWhere: one diff item of a known shape (kube_state's drift texts: "replicas …", "nodeSelector …",
// "selector …", "port … targetPort …", "container <name> <field> …").
func driftItemWhere(d string) decide.Where {
	switch {
	case strings.HasPrefix(d, "replicas"):
		return decide.Capacity
	case strings.HasPrefix(d, "nodeSelector"), strings.HasPrefix(d, "affinity"), strings.HasPrefix(d, "tolerations"):
		return decide.Scheduling
	case strings.HasPrefix(d, "selector"), strings.HasPrefix(d, "port "):
		return decide.Network
	case strings.HasPrefix(d, "container "):
		f := strings.Fields(d)
		if len(f) < 3 {
			return ""
		}
		switch {
		case f[2] == "image":
			return decide.Image
		case strings.HasPrefix(f[2], "limits.") || strings.HasPrefix(f[2], "requests."):
			return decide.Resources
		case strings.Contains(f[2], "Probe"):
			return decide.Probe
		case f[2] == "env", f[2] == "args", f[2] == "command":
			return decide.RuntimeConfig
		case f[2] == "envFrom", strings.HasPrefix(f[2], "volume"):
			return decide.StartupConfig
		}
	}
	return ""
}

// driftKeywords: the scorer's former keyword table (yardstick v1's driftWhere, in its order) for diffs of no known
// shape, with the routing words the scorer did not have (network) checked before env (a "targetPort" holds no env).
var driftKeywords = []struct {
	where decide.Where
	keys  []string
}{
	{decide.Image, []string{"image"}},
	{decide.Probe, []string{"probe"}},
	{decide.Resources, []string{"limit", "request", "cpu", "memory"}},
	{decide.Scheduling, []string{"affinity", "toleration", "nodeselector", "taint"}},
	{decide.Capacity, []string{"replicas"}},
	{decide.StartupConfig, []string{"secret", "volume", "configmap"}},
	{decide.Network, []string{"selector", "targetport"}},
	{decide.RuntimeConfig, []string{"env", "args", "command"}},
}
