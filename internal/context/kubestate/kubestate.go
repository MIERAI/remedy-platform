// Package kubestate: a port.ContextProvider that reads the Kubernetes API (read-only: `kubectl get`, nothing else)
// for the facts kube-state-metrics does not carry and the model kept guessing wrong in the fault zoo's held-out set
// (design §6.14):
//
//   - why the target's pods do not run: Pending pods with the scheduler's reason (PodScheduled=False: PVC missing /
//     unbound, nodeSelector / node affinity, pod (anti-)affinity, insufficient resources, taints), pods that cannot
//     even be created (ReplicaSet ReplicaFailure / FailedCreate: exceeded quota, admission), init containers that
//     crash or hang, containers stuck on their configuration (CreateContainerConfigError), containers that are
//     scheduled but blocked (ContainerCreating with FailedMount, image pull failures, crash loops: blocked.go), with the
//     Warning events;
//   - whether the namespace's Services route anywhere: a selector that matches no pod (while the workload of the same
//     name has Ready pods), a targetPort that is not the pods' port of that name, no ready endpoints;
//   - objects the repository does not declare (a hand-made copy, a leftover Job / CronJob; stray.go), when a desired
//     state is known;
//   - an HPA that owns the target's replica count and is at its maxReplicas;
//   - cheap network hints: NetworkPolicies changed shortly before the symptom (which workloads they isolate, who may
//     still reach them), pods with dnsPolicy None.
//
// Output: target labels (Label*, always set once the API answered, for rules: "" = unknown) and one annotation
// (AnnotationState, document k8s_state for the AI) — only when something is abnormal. A healthy namespace adds
// no text: extra documents that say nothing about the symptom steer a small model away (design §6.13, db-down).
//
// The API gives the state when the diagnosis runs, not at the symptom start: a replay (no cluster) keeps the
// labels / text recorded with the symptom and does not run this provider.
package kubestate

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// AnnotationState: the abnormal facts as text (document k8s_state).
const AnnotationState = "remedy.k8s_state"

// Target labels. Counts / 0-1 flags are numbers (rules use them as literal evidence); "" = the API did not answer.
const (
	LabelSeen                = "remedy_k8s_seen"                  // 1 = the API answered for this namespace
	LabelPending             = "remedy_k8s_pending"               // the target's Pending pods
	LabelUnschedulable       = "remedy_k8s_unschedulable"         // of them: PodScheduled=False / Unschedulable
	LabelUnschedulableKnown  = "remedy_k8s_unschedulable_known"   // 1 = every unschedulable pod has a reason class other than "other"
	LabelUnschedulableReason = "remedy_k8s_unschedulable_reasons" // classes, "+"-joined ("none")
	LabelCreateFailed        = "remedy_k8s_create_failed"         // pods cannot be created: quota | admission | other | none
	LabelCreateQuota         = "remedy_k8s_create_failed_quota"   // 1 = creation refused by a ResourceQuota
	LabelInitBlocked         = "remedy_k8s_init_blocked"          // pods whose init containers crash or hang
	LabelBlocked             = "remedy_k8s_blocked"               // the target's pods that are scheduled but blocked (ContainerCreating / image pull / crash loop)
	LabelBlockedReason       = "remedy_k8s_blocked_reason"        // their classes: image_pull | mount | sandbox | crashloop | other, "+"-joined ("none")
	LabelHPA                 = "remedy_k8s_hpa"                   // the HPA that scales the target ("none")
	LabelHPAMax              = "remedy_k8s_hpa_max"               // its maxReplicas ("" without HPA)
	LabelHPAAtMax            = "remedy_k8s_hpa_at_max"            // 1 = current ≥ max and it wants more (ScalingLimited / desired > max)
	LabelSvcMisrouted        = "remedy_k8s_svc_misrouted"         // Services of the namespace changed recently that route to no / the wrong pods
	LabelSvcMisroutedNames   = "remedy_k8s_svc_misrouted_names"   // their names, "+"-joined ("none")
	// port_suspect Services changed recently (a targetPort that disagrees only with the declared container ports while
	// the endpoints are Ready): a cause only with evidence that traffic stops arriving (rule service-misrouted)
	LabelSvcPortSuspect     = "remedy_k8s_svc_port_suspect"
	LabelSvcPortSuspectName = "remedy_k8s_svc_port_suspect_name" // the one such Service ("none" unless exactly one)
	// drift (drift.go; only with a desired state: "" = not compared)
	LabelDrift        = "remedy_k8s_drift"         // objects of the namespace that differ from gitops AND were changed recently
	LabelDriftObjects = "remedy_k8s_drift_objects" // them, <Kind>/<name> "+"-joined ("none")
	LabelDriftKind    = "remedy_k8s_drift_kind"    // the one recently drifted object's kind ("" unless exactly one)
	LabelDriftName    = "remedy_k8s_drift_name"    // … and name
	// … and its fields the repository does not declare at all, "+"-joined ("" = none)
	LabelDriftUndeclared = "remedy_k8s_drift_undeclared"
	LabelDriftDiffs      = "remedy_k8s_drift_diffs" // … and what differs ("; "-joined, at most 200 characters)
	// declared env values that differ live and were written recently (drift_env.go). Evidence for the diagnosis only:
	// not counted in LabelDrift, so no resync follows from it (2026-12-09: diagnosis first, the action unchanged).
	LabelEnvChanged = "remedy_k8s_env_changed"
	// LabelDriftEnv: how many diffs of the recent drift are env values changed live (axisrules.EnvDrift). Written only by
	// a provider with EnvValueDrift (lab tier), and only when there are some: without it the labels are as before.
	LabelDriftEnv = "remedy_k8s_drift_env"
	// pods of the target whose container image is not the one of the ReplicaSet template they were created from (an
	// in-place change of the pod: a chaos / fault-injection tool, a debugging patch — not a rollout, not the repository)
	LabelPodMutated = "remedy_k8s_pod_mutated"
	// undeclared objects (stray.go; only with a desired state): live, owned by nobody, written by no gitops applier,
	// not in the repository. Not part of the drift labels: there is nothing to resync a stray to.
	LabelStray        = "remedy_k8s_stray"         // such objects created shortly before the symptom
	LabelStrayObjects = "remedy_k8s_stray_objects" // them, <Kind>/<name> "+"-joined, at most 5 ("none")
)

// Getter: read-only access to one namespace's objects (`kubectl get <kinds> -o json`).
type Getter interface {
	Get(ctx context.Context, namespace string, kinds ...string) ([]byte, error)
}

// Kubectl: a Getter over the kubectl binary. Only the verb get is ever run; Kubeconfig is required (never the
// user's default config).
type Kubectl struct {
	Bin        string // default kubectl
	Kubeconfig string
	Context    string
	Timeout    time.Duration // per call; default 20s
}

var kindRe = regexp.MustCompile(`^[a-z][a-z0-9.]*$`)

// Get implements Getter.
func (k Kubectl) Get(ctx context.Context, namespace string, kinds ...string) ([]byte, error) {
	if k.Kubeconfig == "" {
		return nil, fmt.Errorf("kubestate: kubeconfig is required")
	}
	if !dnsRe.MatchString(namespace) {
		return nil, fmt.Errorf("kubestate: bad namespace %q", namespace)
	}
	for _, kd := range kinds {
		if !kindRe.MatchString(kd) {
			return nil, fmt.Errorf("kubestate: bad kind %q", kd)
		}
	}
	to := k.Timeout
	if to <= 0 {
		to = 20 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, to+5*time.Second)
	defer cancel()
	bin := k.Bin
	if bin == "" {
		bin = "kubectl"
	}
	args := []string{"--kubeconfig", k.Kubeconfig}
	if k.Context != "" {
		args = append(args, "--context", k.Context)
	}
	args = append(args, "--request-timeout", to.String(), "-n", namespace, "get", strings.Join(kinds, ","), "-o", "json",
		"--show-managed-fields") // the write times of Services / NetworkPolicies ("changed shortly before")
	return k.run(ctx, bin, args, kinds)
}

// GetCluster implements ClusterGetter (cluster.go): `get <kinds> -A`, the verb get only.
func (k Kubectl) GetCluster(ctx context.Context, kinds ...string) ([]byte, error) {
	if k.Kubeconfig == "" {
		return nil, fmt.Errorf("kubestate: kubeconfig is required")
	}
	for _, kd := range kinds {
		if !kindRe.MatchString(kd) {
			return nil, fmt.Errorf("kubestate: bad kind %q", kd)
		}
	}
	to := k.Timeout
	if to <= 0 {
		to = 20 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, to+5*time.Second)
	defer cancel()
	bin := k.Bin
	if bin == "" {
		bin = "kubectl"
	}
	args := []string{"--kubeconfig", k.Kubeconfig}
	if k.Context != "" {
		args = append(args, "--context", k.Context)
	}
	args = append(args, "--request-timeout", to.String(), "get", strings.Join(kinds, ","), "-A", "-o", "json", "--show-managed-fields")
	return k.run(ctx, bin, args, kinds)
}

func (k Kubectl) run(ctx context.Context, bin string, args, kinds []string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	var errb strings.Builder
	cmd.Stderr = &errb
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("kubectl get %s: %v: %s", strings.Join(kinds, ","), err, truncate(strings.TrimSpace(errb.String()), 300))
	}
	return out, nil
}

// Provider: see the package doc.
type Provider struct {
	Get Getter
	// Desired: the namespace's objects as the gitops repository declares them (rendered); nil = no drift check.
	Desired  func(ctx context.Context, s contract.Symptom) ([]map[string]any, error)
	Lookback time.Duration // "changed shortly before the symptom": this long before its start (default 2h)
	// Appliers / IgnoreManagers: see Snapshot (nil = defaults).
	Appliers, IgnoreManagers []string
	// WithoutBlocked / WithoutStrays leave out the blocked-pod evidence (blocked.go) / the undeclared-object findings
	// (stray.go): for comparing runs with and without them on the same build (kube_state.without).
	WithoutBlocked, WithoutStrays bool
	// EnvValueDrift: LAB ONLY (action_policy.tier lab, decide.TierDiff): a declared literal env value changed live is
	// drift, not only evidence (drift_env_lab.go). false = the default tier: evidence only.
	EnvValueDrift bool
	// StrayOverDrift / DriftMemory: fixes_2026_12_14 (fixes_20261214.go): a stray object that names a drifted object
	// (LabelStrayDrives); drifts seen shortly before and restored since (LabelDriftRestored). Off = as before.
	StrayOverDrift, DriftMemory bool
	memory                      driftMemory
	// ClusterWide (fixes_2026_12_14.stray_cluster): also look outside the namespace (cluster.go): foreign workloads that
	// take the capacity the namespace's Pending pods need, cluster-level admission objects changed shortly before that
	// apply to the namespace. Needs a Getter that is a ClusterGetter. false = the namespace only, as before.
	ClusterWide bool
	// ContainerScope (fixes_2026_12_14.container_scope): the names of the target's failing containers
	// (LabelFailingContainers, container_scope.go). false = no label, as before.
	ContainerScope bool
	warned         sync.Map         // namespaces warned about (AppliersSeen)
	Now            func() time.Time // tests
}

// DefaultLookback: how far before the symptom a Service / NetworkPolicy change counts as recent.
const DefaultLookback = 2 * time.Hour

// Kinds read per namespace (one call), and the events (a second call, Warnings only).
var Kinds = []string{"pods", "replicasets", "deployments", "statefulsets", "services", "endpointslices.discovery.k8s.io",
	"horizontalpodautoscalers.autoscaling", "networkpolicies.networking.k8s.io", "persistentvolumeclaims",
	"jobs.batch", "cronjobs.batch"}

var dnsRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$`)

// Enrich implements port.ContextProvider. Targets without namespace / name are left alone; an API error is returned
// (the orchestrator logs it and goes on without the facts).
func (p *Provider) Enrich(ctx context.Context, s *contract.Symptom) error {
	ns, name := s.Target.Namespace, s.Target.Name
	if s.Target.Kind != "k8s-workload" || ns == "" || name == "" || !dnsRe.MatchString(ns) || !dnsRe.MatchString(name) {
		return nil
	}
	objs, err := p.Get.Get(ctx, ns, Kinds...)
	if err != nil {
		return fmt.Errorf("kubestate: %w", err)
	}
	evs, err := p.Get.Get(ctx, ns, "events")
	if err != nil {
		evs = nil // events are optional (RBAC may not allow them)
	}
	now := time.Now()
	if p.Now != nil {
		now = p.Now()
	}
	lb := p.Lookback
	if lb <= 0 {
		lb = DefaultLookback
	}
	since := now.Add(-lb)
	if !s.StartsAt.IsZero() {
		since = s.StartsAt.Add(-lb)
	}
	snap, err := Parse(objs, evs)
	if err != nil {
		return fmt.Errorf("kubestate: %w", err)
	}
	f := snap.Analyze(ns, name, since, now)
	if p.WithoutBlocked {
		f.Workload.Blocked, f.Workload.BlockedClasses = nil, nil
		for i := range f.Others {
			f.Others[i].Blocked, f.Others[i].BlockedClasses = nil, nil
		}
	}
	snap.Appliers, snap.Ignore = p.Appliers, p.IgnoreManagers
	if p.Desired != nil {
		if desired, err := p.Desired(ctx, *s); err == nil && len(desired) > 0 {
			if seen, any := snap.AppliersSeen(); any && !seen {
				if _, done := p.warned.LoadOrStore(ns, true); !done {
					slog.Warn("kube_state: no write in this namespace comes from a configured applier (kube_state.appliers); "+
						"fields the repository does not declare will all look out of band", "namespace", ns, "appliers", snap.Appliers)
				}
			}
			f.Drift, f.DriftChecked = snap.Drift(desired, since), true
			f.EnvChanges = snap.EnvChanges(desired, since)
			if p.EnvValueDrift { // LAB ONLY (action_policy.tier lab): env values changed live are drift
				f.Drift = envAsDrift(f.Drift, f.EnvChanges)
				logEnvDrift(ns, s.ID, f.Drift)
			}
			if !p.WithoutStrays {
				f.Strays = snap.Strays(desired, since)
			}
		}
	}
	if cg, ok := p.Get.(ClusterGetter); ok && p.ClusterWide {
		f.Cluster = p.clusterFacts(ctx, cg, snap, f, since)
	}
	labels := make(map[string]string, len(s.Target.Labels)+14)
	for k, v := range s.Target.Labels {
		labels[k] = v
	}
	for k, v := range f.Labels() {
		labels[k] = v
	}
	fxLabels, fxLines := p.fixes20261214(ns, snap, f, s.StartsAt, now)
	for k, v := range fxLabels {
		labels[k] = v
	}
	for k, v := range p.containerScopeLabel(snap, f) {
		labels[k] = v
	}
	s.Target.Labels = labels
	ann := make(map[string]string, len(s.Annotations)+1)
	for k, v := range s.Annotations {
		ann[k] = v
	}
	delete(ann, AnnotationState)
	if f.Notable() {
		ann[AnnotationState] = f.Text()
	}
	if len(fxLines) > 0 { // only with a fixes_2026_12_14 switch on
		head := strings.TrimRight(ann[AnnotationState], "\n")
		if head != "" {
			head += "\n"
		}
		ann[AnnotationState] = head + strings.Join(fxLines, "\n") + "\n"
	}
	s.Annotations = ann
	return nil
}

// ---------------------------------------------------------------- objects

type meta struct {
	Name              string            `json:"name"`
	Labels            map[string]string `json:"labels"`
	CreationTimestamp time.Time         `json:"creationTimestamp"`
	DeletionTimestamp *time.Time        `json:"deletionTimestamp"`
	OwnerReferences   []struct {
		Kind string `json:"kind"`
		Name string `json:"name"`
	} `json:"ownerReferences"`
	ManagedFields []managedEntry `json:"managedFields"`
}

// changedAt: the last write to the object (managedFields), else its creation.
func (m meta) changedAt() time.Time {
	t := m.CreationTimestamp
	for _, f := range m.ManagedFields {
		if f.Time != nil && f.Time.After(t) {
			t = *f.Time
		}
	}
	return t
}

func (m meta) owner() (string, string) {
	if len(m.OwnerReferences) == 0 {
		return "", ""
	}
	return m.OwnerReferences[0].Kind, m.OwnerReferences[0].Name
}

type containerPort struct {
	Name          string `json:"name"`
	ContainerPort int    `json:"containerPort"`
}

type container struct {
	Name      string          `json:"name"`
	Image     string          `json:"image"`
	Command   []string        `json:"command"`
	Args      []string        `json:"args"`
	Ports     []containerPort `json:"ports"`
	Resources struct {
		Limits   map[string]string `json:"limits"`
		Requests map[string]string `json:"requests"`
	} `json:"resources"`
	LivenessProbe  *probe `json:"livenessProbe"`
	ReadinessProbe *probe `json:"readinessProbe"`
	Env            []struct {
		Name      string          `json:"name"`
		Value     string          `json:"value"`
		ValueFrom json.RawMessage `json:"valueFrom"`
	} `json:"env"`
}

type probe struct {
	HTTPGet *struct {
		Path string `json:"path"`
		Port any    `json:"port"`
	} `json:"httpGet"`
}

type podSpec struct {
	Containers     []container `json:"containers"`
	InitContainers []container `json:"initContainers"`
	DNSPolicy      string      `json:"dnsPolicy"`
	DNSConfig      *struct {
		Nameservers []string `json:"nameservers"`
		Searches    []string `json:"searches"`
	} `json:"dnsConfig"`
	NodeSelector map[string]string `json:"nodeSelector"`
	Affinity     map[string]any    `json:"affinity"`
	Tolerations  []toleration      `json:"tolerations"`
}

type toleration struct {
	Key      string `json:"key"`
	Operator string `json:"operator"`
	Value    string `json:"value"`
	Effect   string `json:"effect"`
}

type condition struct {
	Type    string `json:"type"`
	Status  string `json:"status"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

type containerState struct {
	Waiting *struct {
		Reason  string `json:"reason"`
		Message string `json:"message"`
	} `json:"waiting"`
	Running *struct {
		StartedAt time.Time `json:"startedAt"`
	} `json:"running"`
	Terminated *struct {
		ExitCode int    `json:"exitCode"`
		Reason   string `json:"reason"`
		Message  string `json:"message"`
	} `json:"terminated"`
}

type containerStatus struct {
	Name         string         `json:"name"`
	Ready        bool           `json:"ready"`
	RestartCount int            `json:"restartCount"`
	State        containerState `json:"state"`
	LastState    containerState `json:"lastState"`
}

// Pod: the fields this package reads.
type Pod struct {
	Metadata meta    `json:"metadata"`
	Spec     podSpec `json:"spec"`
	Status   struct {
		Phase                 string            `json:"phase"`
		Conditions            []condition       `json:"conditions"`
		ContainerStatuses     []containerStatus `json:"containerStatuses"`
		InitContainerStatuses []containerStatus `json:"initContainerStatuses"`
	} `json:"status"`
}

func (p Pod) cond(t string) *condition {
	for i := range p.Status.Conditions {
		if p.Status.Conditions[i].Type == t {
			return &p.Status.Conditions[i]
		}
	}
	return nil
}

func (p Pod) ready() bool {
	c := p.cond("Ready")
	return c != nil && c.Status == "True"
}

func (p Pod) live() bool {
	return p.Metadata.DeletionTimestamp == nil && p.Status.Phase != "Succeeded" && p.Status.Phase != "Failed"
}

type labelSelector struct {
	MatchLabels      map[string]string `json:"matchLabels"`
	MatchExpressions []struct {
		Key      string   `json:"key"`
		Operator string   `json:"operator"`
		Values   []string `json:"values"`
	} `json:"matchExpressions"`
}

// matches: a label selector against labels (empty selector = everything, like Kubernetes).
func (sel labelSelector) matches(l map[string]string) bool {
	for k, v := range sel.MatchLabels {
		if l[k] != v {
			return false
		}
	}
	for _, e := range sel.MatchExpressions {
		v, has := l[e.Key]
		in := false
		for _, x := range e.Values {
			if x == v {
				in = true
			}
		}
		switch e.Operator {
		case "In":
			if !has || !in {
				return false
			}
		case "NotIn":
			if has && in {
				return false
			}
		case "Exists":
			if !has {
				return false
			}
		case "DoesNotExist":
			if has {
				return false
			}
		}
	}
	return true
}

func (sel labelSelector) String() string {
	parts := make([]string, 0, len(sel.MatchLabels)+len(sel.MatchExpressions))
	for k, v := range sel.MatchLabels {
		parts = append(parts, k+"="+v)
	}
	for _, e := range sel.MatchExpressions {
		parts = append(parts, fmt.Sprintf("%s %s (%s)", e.Key, e.Operator, strings.Join(e.Values, ",")))
	}
	sort.Strings(parts)
	if len(parts) == 0 {
		return "(everything)"
	}
	return strings.Join(parts, ",")
}

// Workload: a Deployment or StatefulSet.
type Workload struct {
	Kind     string
	Metadata meta `json:"metadata"`
	Spec     struct {
		Replicas *int          `json:"replicas"`
		Selector labelSelector `json:"selector"`
		Template struct {
			Metadata struct {
				Labels map[string]string `json:"labels"`
			} `json:"metadata"`
			Spec podSpec `json:"spec"`
		} `json:"template"`
	} `json:"spec"`
	Status struct {
		ReadyReplicas int         `json:"readyReplicas"`
		Conditions    []condition `json:"conditions"`
	} `json:"status"`
}

func (w Workload) desired() int {
	if w.Spec.Replicas == nil {
		return 1
	}
	return *w.Spec.Replicas
}

// ReplicaSet: owner + conditions (ReplicaFailure).
type ReplicaSet struct {
	Metadata meta `json:"metadata"`
	Spec     struct {
		Replicas *int `json:"replicas"`
		Template struct {
			Spec podSpec `json:"spec"`
		} `json:"template"`
	} `json:"spec"`
	Status struct {
		Conditions []condition `json:"conditions"`
	} `json:"status"`
}

// Service: selector + ports.
type Service struct {
	Metadata meta `json:"metadata"`
	Spec     struct {
		Type     string            `json:"type"`
		Selector map[string]string `json:"selector"`
		Ports    []struct {
			Name       string `json:"name"`
			Port       int    `json:"port"`
			TargetPort any    `json:"targetPort"` // int or string
		} `json:"ports"`
	} `json:"spec"`
}

// EndpointSlice: endpoints of one Service.
type EndpointSlice struct {
	Metadata  meta `json:"metadata"`
	Endpoints []struct {
		Conditions struct {
			Ready *bool `json:"ready"`
		} `json:"conditions"`
	} `json:"endpoints"`
}

// HPA: autoscaling/v2 (v1 has the same replica fields).
type HPA struct {
	Metadata meta `json:"metadata"`
	Spec     struct {
		ScaleTargetRef struct {
			Kind string `json:"kind"`
			Name string `json:"name"`
		} `json:"scaleTargetRef"`
		MinReplicas *int `json:"minReplicas"`
		MaxReplicas int  `json:"maxReplicas"`
	} `json:"spec"`
	Status struct {
		CurrentReplicas int         `json:"currentReplicas"`
		DesiredReplicas int         `json:"desiredReplicas"`
		Conditions      []condition `json:"conditions"`
	} `json:"status"`
}

type peer struct {
	PodSelector       *labelSelector `json:"podSelector"`
	NamespaceSelector *labelSelector `json:"namespaceSelector"`
	IPBlock           *struct {
		CIDR string `json:"cidr"`
	} `json:"ipBlock"`
}

// NetworkPolicy: ingress / egress rules.
type NetworkPolicy struct {
	Metadata meta `json:"metadata"`
	Spec     struct {
		PodSelector labelSelector `json:"podSelector"`
		PolicyTypes []string      `json:"policyTypes"`
		Ingress     []struct {
			From []peer `json:"from"`
		} `json:"ingress"`
		Egress []struct {
			To []peer `json:"to"`
		} `json:"egress"`
	} `json:"spec"`
}

// PVC: name + phase.
type PVC struct {
	Metadata meta `json:"metadata"`
	Status   struct {
		Phase string `json:"phase"`
	} `json:"status"`
}

// Event: a Warning event.
type Event struct {
	Type           string `json:"type"`
	Reason         string `json:"reason"`
	Message        string `json:"message"`
	Count          int    `json:"count"`
	InvolvedObject struct {
		Kind string `json:"kind"`
		Name string `json:"name"`
	} `json:"involvedObject"`
	LastTimestamp *time.Time `json:"lastTimestamp"`
	EventTime     *time.Time `json:"eventTime"`
	Metadata      meta       `json:"metadata"`
}

func (e Event) at() time.Time {
	switch {
	case e.LastTimestamp != nil:
		return *e.LastTimestamp
	case e.EventTime != nil:
		return *e.EventTime
	}
	return e.Metadata.CreationTimestamp
}

// Snapshot: one namespace's objects.
type Snapshot struct {
	Pods        []Pod
	ReplicaSets []ReplicaSet
	Workloads   []Workload
	Services    []Service
	Slices      []EndpointSlice
	HPAs        []HPA
	NetPols     []NetworkPolicy
	PVCs        []PVC
	Batches     []Batch // Jobs and CronJobs
	Events      []Event
	// Appliers: field managers that apply the gitops repository (default DefaultAppliers); Ignore: managers whose
	// writes are never out-of-band changes (default DefaultIgnoredManagers). drift_owned.go.
	Appliers, Ignore []string
}

// Parse reads `kubectl get … -o json` output (a List, or a single object) of the kinds in Kinds, and the events.
func Parse(objs, events []byte) (*Snapshot, error) {
	var list struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(objs, &list); err != nil {
		return nil, err
	}
	s := &Snapshot{}
	for _, raw := range list.Items {
		var k struct {
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal(raw, &k); err != nil {
			return nil, err
		}
		var err error
		switch k.Kind {
		case "Pod":
			var x Pod
			err = json.Unmarshal(raw, &x)
			s.Pods = append(s.Pods, x)
		case "ReplicaSet":
			var x ReplicaSet
			err = json.Unmarshal(raw, &x)
			s.ReplicaSets = append(s.ReplicaSets, x)
		case "Deployment", "StatefulSet":
			var x Workload
			err = json.Unmarshal(raw, &x)
			x.Kind = k.Kind
			s.Workloads = append(s.Workloads, x)
		case "Service":
			var x Service
			err = json.Unmarshal(raw, &x)
			s.Services = append(s.Services, x)
		case "EndpointSlice":
			var x EndpointSlice
			err = json.Unmarshal(raw, &x)
			s.Slices = append(s.Slices, x)
		case "HorizontalPodAutoscaler":
			var x HPA
			err = json.Unmarshal(raw, &x)
			s.HPAs = append(s.HPAs, x)
		case "NetworkPolicy":
			var x NetworkPolicy
			err = json.Unmarshal(raw, &x)
			s.NetPols = append(s.NetPols, x)
		case "Job", "CronJob":
			var x Batch
			err = json.Unmarshal(raw, &x)
			x.Kind = k.Kind
			s.Batches = append(s.Batches, x)
		case "PersistentVolumeClaim":
			var x PVC
			err = json.Unmarshal(raw, &x)
			s.PVCs = append(s.PVCs, x)
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", k.Kind, err)
		}
	}
	if len(events) > 0 {
		var el struct {
			Items []Event `json:"items"`
		}
		if err := json.Unmarshal(events, &el); err != nil {
			return nil, fmt.Errorf("events: %w", err)
		}
		for _, e := range el.Items {
			if e.Type == "Warning" {
				s.Events = append(s.Events, e)
			}
		}
	}
	return s, nil
}

// ---------------------------------------------------------------- analysis

// PodIssue: one pod that does not run, and why.
type PodIssue struct {
	Pod     string
	What    string   // unschedulable | init | config
	Classes []string // unschedulable: reason classes (Classify)
	Detail  string   // the scheduler / kubelet message, or the init container's state
	Count   int      // blocked: pods in the group
}

// WorkloadFacts: one workload's pods that do not run.
type WorkloadFacts struct {
	Kind, Name     string
	Found          bool
	Desired, Ready int
	Pending        int
	Unschedulable  []PodIssue
	CreateFailed   string // quota | admission | other | ""
	CreateMessage  string
	Init           []PodIssue
	Config         []PodIssue
	Blocked        []PodIssue // scheduled but not running: ContainerCreating / image pull / crash loop, with the pods' events (blocked.go)
	BlockedClasses []string
	DNS            string // dnsPolicy None / custom nameservers, as text
	Events         []string
	// Mutated: pods whose container image differs from their ReplicaSet's template ("pod container: image (template
	// image)"), at most mutatedMax.
	Mutated  []string
	NMutated int
}

// mutatedMax: how many mutated pods are listed in the text.
const mutatedMax = 3

func (w WorkloadFacts) troubled() bool {
	return len(w.Unschedulable) > 0 || w.CreateFailed != "" || len(w.Init) > 0 || len(w.Config) > 0 || len(w.Blocked) > 0 || w.NMutated > 0
}

// HPAFacts: the HPA that scales the target.
type HPAFacts struct {
	Name                       string
	Min, Max, Current, Desired int
	Limited                    string // ScalingLimited=True reason (TooManyReplicas …)
}

// AtMax: at its ceiling and wanting more (a ceiling that is also the floor and that nobody needs above is no fact).
func (h *HPAFacts) AtMax() bool {
	return h != nil && h.Max > 0 && h.Current >= h.Max && (h.Desired > h.Max || h.Limited == "TooManyReplicas")
}

// ServiceFacts: a Service that does not route where it should.
type ServiceFacts struct {
	Name string
	// Problem: selector_mismatch | backend_scaled_to_zero | backend_not_ready | no_pods | port_mismatch | port_suspect |
	// no_ready_endpoints. port_mismatch = routing that cannot work (a named targetPort no selected container has: the
	// endpoints carry no port for it); port_suspect = a targetPort that differs from what the containers DECLARE while
	// the endpoints are Ready — declared container ports are documentation only (an app listening on an undeclared port
	// serves fine), so it is informational, never a cause by itself.
	Problem   string
	Detail    string
	ChangedAt time.Time
	Recent    bool // changed within the lookback before the symptom
}

// Misrouted: the Service itself is wrong (not its backend being down).
func (s ServiceFacts) Misrouted() bool {
	return s.Problem == "selector_mismatch" || s.Problem == "port_mismatch"
}

// NetPolFacts: a NetworkPolicy changed shortly before the symptom.
type NetPolFacts struct {
	Name      string
	ChangedAt time.Time
	Text      string
}

// Facts: everything Analyze found.
type Facts struct {
	Namespace, Target string
	Since             time.Time
	Workload          WorkloadFacts
	HPA               *HPAFacts
	Others            []WorkloadFacts // other workloads of the namespace whose pods do not run (or use dnsPolicy None)
	Services          []ServiceFacts
	NetPols           []NetPolFacts
	Drift             []DriftFinding // live ≠ gitops desired (DriftChecked: compared at all)
	DriftChecked      bool
	Strays            []StrayFinding // live objects the repository does not declare (stray.go; only with a desired state)
	EnvChanges        []EnvChange    // declared env values that differ live (drift_env.go): evidence only, not drift
	Cluster           *ClusterFacts  // outside the namespace (cluster.go; nil = fixes_2026_12_14.stray_cluster off)
}

// RecentDrift: drifted objects changed after Since.
func (f Facts) RecentDrift() []DriftFinding {
	var out []DriftFinding
	for _, d := range f.Drift {
		if d.Recent {
			out = append(out, d)
		}
	}
	return out
}

// Classify: reason classes of a scheduler message (PodScheduled=False / FailedScheduling).
func Classify(msg string) []string {
	m := strings.ToLower(msg)
	set := map[string]bool{}
	for _, c := range []struct{ class, needle string }{
		{"pvc_missing", "persistentvolumeclaim \""},
		{"pvc_unbound", "unbound immediate persistentvolumeclaims"},
		{"volume", "didn't find available persistent volumes"},
		{"volume", "volume node affinity conflict"},
		{"node_selector", "didn't match pod's node affinity/selector"},
		{"node_selector", "didn't match node selector"},
		{"pod_affinity", "didn't match pod affinity rules"},
		{"pod_affinity", "didn't match pod anti-affinity rules"},
		{"pod_affinity", "didn't satisfy existing pods anti-affinity rules"},
		{"insufficient_resources", "insufficient "},
		{"insufficient_resources", "too many pods"},
		{"taint", "untolerated taint"},
		{"taint", "had taint"},
		{"node_unschedulable", "node(s) were unschedulable"},
	} {
		if strings.Contains(m, c.needle) {
			if c.class == "pvc_missing" && !strings.Contains(m, "not found") {
				continue
			}
			set[c.class] = true
		}
	}
	if len(set) == 0 {
		return []string{"other"}
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// CreateClass: why a ReplicaSet could not create pods.
func CreateClass(msg string) string {
	m := strings.ToLower(msg)
	switch {
	case strings.Contains(m, "exceeded quota") || strings.Contains(m, "must specify limits") || strings.Contains(m, "must specify requests"):
		return "quota"
	case strings.Contains(m, "forbidden") || strings.Contains(m, "admission") || strings.Contains(m, "violates podsecurity") || strings.Contains(m, "denied"):
		return "admission"
	}
	return "other"
}

func (s *Snapshot) workload(name string) *Workload {
	for i := range s.Workloads {
		if s.Workloads[i].Metadata.Name == name {
			return &s.Workloads[i]
		}
	}
	return nil
}

// podsOf: live pods of a workload (selector match; the selector of a Deployment / StatefulSet is never empty).
func (s *Snapshot) podsOf(w *Workload) []Pod {
	var out []Pod
	for _, p := range s.Pods {
		if p.live() && w.Spec.Selector.matches(p.Metadata.Labels) {
			out = append(out, p)
		}
	}
	return out
}

// Analyze: the facts for target (a workload name; a pod name is resolved to its workload) in the namespace.
// since: the start of "shortly before the symptom"; now: when the snapshot was taken.
func (s *Snapshot) Analyze(namespace, target string, since, now time.Time) Facts {
	f := Facts{Namespace: namespace, Target: target, Since: since}
	w := s.workload(target)
	if w == nil { // a pod name: its ReplicaSet's / StatefulSet's owner
		for _, p := range s.Pods {
			if p.Metadata.Name != target {
				continue
			}
			kind, owner := p.Metadata.owner()
			if kind == "ReplicaSet" {
				for _, rs := range s.ReplicaSets {
					if rs.Metadata.Name == owner {
						_, owner = rs.Metadata.owner()
					}
				}
			}
			w = s.workload(owner)
		}
	}
	if w != nil {
		f.Workload = s.workloadFacts(w, since, now, true)
		for i := range s.HPAs {
			h := s.HPAs[i]
			if h.Spec.ScaleTargetRef.Name == w.Metadata.Name && h.Spec.ScaleTargetRef.Kind == w.Kind {
				hf := &HPAFacts{Name: h.Metadata.Name, Max: h.Spec.MaxReplicas, Current: h.Status.CurrentReplicas, Desired: h.Status.DesiredReplicas, Min: 1}
				if h.Spec.MinReplicas != nil {
					hf.Min = *h.Spec.MinReplicas
				}
				for _, c := range h.Status.Conditions {
					if c.Type == "ScalingLimited" && c.Status == "True" {
						hf.Limited = c.Reason
					}
				}
				f.HPA = hf
			}
		}
	} else {
		f.Workload = WorkloadFacts{Name: target}
	}
	for i := range s.Workloads {
		o := &s.Workloads[i]
		if w != nil && o.Metadata.Name == w.Metadata.Name {
			continue
		}
		if of := s.workloadFacts(o, since, now, false); of.troubled() || of.DNS != "" {
			f.Others = append(f.Others, of)
		}
	}
	f.Services = s.services(since)
	f.NetPols = s.netpols(since)
	return f
}

// mutatedImage: "<pod> <container>: <image> (template <image>)" when a container of the pod runs another image than the
// pod template of the ReplicaSet that owns it; "" otherwise (also without the ReplicaSet in the snapshot).
func (s *Snapshot) mutatedImage(p Pod) string {
	kind, owner := p.Metadata.owner()
	if kind != "ReplicaSet" {
		return ""
	}
	for _, rs := range s.ReplicaSets {
		if rs.Metadata.Name != owner {
			continue
		}
		for _, c := range p.Spec.Containers {
			for _, tc := range rs.Spec.Template.Spec.Containers {
				if tc.Name == c.Name && tc.Image != "" && c.Image != "" && normImage(tc.Image) != normImage(c.Image) {
					return fmt.Sprintf("%s %s: %s (template %s)", p.Metadata.Name, c.Name, c.Image, tc.Image)
				}
			}
		}
	}
	return ""
}

func (s *Snapshot) workloadFacts(w *Workload, since, now time.Time, events bool) WorkloadFacts {
	wf := WorkloadFacts{Kind: w.Kind, Name: w.Metadata.Name, Found: true, Desired: w.desired(), Ready: w.Status.ReadyReplicas}
	pods := s.podsOf(w)
	podNames := map[string]bool{}
	for _, p := range pods {
		podNames[p.Metadata.Name] = true
		if m := s.mutatedImage(p); m != "" {
			wf.NMutated++
			if len(wf.Mutated) < mutatedMax {
				wf.Mutated = append(wf.Mutated, truncate(redact(m), 200))
			}
		}
		if p.Status.Phase == "Pending" {
			wf.Pending++
		}
		if c := p.cond("PodScheduled"); c != nil && c.Status == "False" && c.Reason == "Unschedulable" {
			wf.Unschedulable = append(wf.Unschedulable, PodIssue{Pod: p.Metadata.Name, What: "unschedulable", Classes: Classify(c.Message), Detail: truncate(c.Message, 300)})
			continue
		}
		if init := initIssue(p, now); init != "" {
			wf.Init = append(wf.Init, PodIssue{Pod: p.Metadata.Name, What: "init", Detail: init})
			continue
		}
		for _, cs := range p.Status.ContainerStatuses {
			if wt := cs.State.Waiting; wt != nil && (wt.Reason == "CreateContainerConfigError" || wt.Reason == "CreateContainerError" || wt.Reason == "RunContainerError") {
				wf.Config = append(wf.Config, PodIssue{Pod: p.Metadata.Name, What: "config", Detail: fmt.Sprintf("container %s: %s: %s", cs.Name, wt.Reason, truncate(redact(wt.Message), 240))})
				break
			}
		}
	}
	// pods that cannot be created: the newest ReplicaSet's ReplicaFailure (StatefulSets report it as an event)
	var newest *ReplicaSet
	for i := range s.ReplicaSets {
		rs := &s.ReplicaSets[i]
		if k, o := rs.Metadata.owner(); k == "Deployment" && o == w.Metadata.Name {
			if newest == nil || rs.Metadata.CreationTimestamp.After(newest.Metadata.CreationTimestamp) {
				newest = rs
			}
		}
	}
	owners := map[string]bool{w.Metadata.Name: true}
	if newest != nil {
		owners[newest.Metadata.Name] = true
		for _, c := range newest.Status.Conditions {
			if c.Type == "ReplicaFailure" && c.Status == "True" {
				wf.CreateFailed, wf.CreateMessage = CreateClass(c.Message), truncate(c.Message, 300)
			}
		}
	}
	if wf.CreateFailed == "" {
		for _, e := range s.Events {
			if e.Reason == "FailedCreate" && owners[e.InvolvedObject.Name] && !e.at().Before(since) && e.at().After(now.Add(-10*time.Minute)) {
				wf.CreateFailed, wf.CreateMessage = CreateClass(e.Message), truncate(e.Message, 300)
			}
		}
	}
	if sp := w.Spec.Template.Spec; sp.DNSPolicy == "None" {
		ns := []string{}
		if sp.DNSConfig != nil {
			ns = sp.DNSConfig.Nameservers
		}
		wf.DNS = fmt.Sprintf("dnsPolicy None: the pods' resolv.conf has only the nameservers of dnsConfig %v (no cluster DNS: Service names resolve only if those servers answer for the cluster domain)", ns)
	}
	var shown map[string]bool
	wf.Blocked, shown, wf.BlockedClasses = s.blockedPods(pods, since, now)
	if events {
		wf.Events = s.eventsFor(owners, podNames, since, shown)
	}
	return wf
}

// initIssue: an init container that crashes (waiting with restarts / terminated non-zero) or has been running a while
// without the pod getting initialized.
func initIssue(p Pod, now time.Time) string {
	if c := p.cond("Initialized"); c == nil || c.Status == "True" {
		return ""
	}
	for _, cs := range p.Status.InitContainerStatuses {
		cmd := ""
		for _, c := range p.Spec.InitContainers {
			if c.Name == cs.Name {
				cmd = truncate(redact(strings.Join(append(append([]string(nil), c.Command...), c.Args...), " ")), 160)
			}
		}
		if cmd != "" {
			cmd = " (command: " + cmd + ")"
		}
		switch {
		case cs.State.Waiting != nil && cs.State.Waiting.Reason != "PodInitializing":
			last := ""
			if t := cs.LastState.Terminated; t != nil {
				last = fmt.Sprintf(", last exit code %d (%s)", t.ExitCode, t.Reason)
			}
			return fmt.Sprintf("init container %s waiting: %s, %d restarts%s%s", cs.Name, cs.State.Waiting.Reason, cs.RestartCount, last, cmd)
		case cs.State.Terminated != nil && cs.State.Terminated.ExitCode != 0:
			return fmt.Sprintf("init container %s exited %d (%s), %d restarts%s", cs.Name, cs.State.Terminated.ExitCode, cs.State.Terminated.Reason, cs.RestartCount, cmd)
		case cs.State.Running != nil && now.Sub(cs.State.Running.StartedAt) > 2*time.Minute:
			return fmt.Sprintf("init container %s running for %s without finishing (the main containers wait for it)%s", cs.Name, now.Sub(cs.State.Running.StartedAt).Round(time.Second), cmd)
		}
	}
	return ""
}

var podSuffix = regexp.MustCompile(`-[a-z0-9]{8,10}-[a-z0-9]{5}\b|-[a-z0-9]{5}\b`)

// eventsFor: the Warning events of a workload's objects since the lookback start, deduplicated (pod names folded),
// most recent first, at most 6.
func (s *Snapshot) eventsFor(owners, pods map[string]bool, since time.Time, skip map[string]bool) []string {
	type agg struct {
		n    int
		last time.Time
		text string
	}
	m := map[string]*agg{}
	for _, e := range s.Events {
		if (!owners[e.InvolvedObject.Name] && !pods[e.InvolvedObject.Name]) || e.at().Before(since) {
			continue
		}
		k, msg := eventKey(e)
		if skip[k] { // already shown with the blocked pod
			continue
		}
		a := m[k]
		if a == nil {
			a = &agg{text: fmt.Sprintf("%s %s: %s", e.InvolvedObject.Kind, e.Reason, msg)}
			m[k] = a
		}
		a.n += max(e.Count, 1)
		if e.at().After(a.last) {
			a.last = e.at()
		}
	}
	all := make([]*agg, 0, len(m))
	for _, a := range m {
		all = append(all, a)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].last.After(all[j].last) })
	var out []string
	for i, a := range all {
		if i == 6 {
			break
		}
		out = append(out, fmt.Sprintf("%s ×%d (last %s)", a.text, a.n, a.last.UTC().Format("15:04:05")))
	}
	return out
}

func (s *Snapshot) services(since time.Time) []ServiceFacts {
	var out []ServiceFacts
	for _, svc := range s.Services {
		if len(svc.Spec.Selector) == 0 || svc.Spec.Type == "ExternalName" {
			continue
		}
		sel := labelSelector{MatchLabels: svc.Spec.Selector}
		var match []Pod
		ready := 0
		for _, p := range s.Pods {
			if p.live() && sel.matches(p.Metadata.Labels) {
				match = append(match, p)
				if p.ready() {
					ready++
				}
			}
		}
		eps := 0
		for _, sl := range s.Slices {
			if sl.Metadata.Labels["kubernetes.io/service-name"] != svc.Metadata.Name {
				continue
			}
			for _, e := range sl.Endpoints {
				if e.Conditions.Ready == nil || *e.Conditions.Ready {
					eps++
				}
			}
		}
		sf := ServiceFacts{Name: svc.Metadata.Name, ChangedAt: svc.Metadata.changedAt()}
		sf.Recent = !sf.ChangedAt.Before(since)
		same := s.workload(svc.Metadata.Name)
		switch {
		case len(match) == 0:
			switch {
			case same != nil && same.Status.ReadyReplicas > 0:
				sf.Problem = "selector_mismatch"
				sf.Detail = fmt.Sprintf("selector %s matches no pod, while %s %s (same name) has %d Ready pods labeled %s",
					sel, same.Kind, same.Metadata.Name, same.Status.ReadyReplicas, labelText(same.Spec.Template.Metadata.Labels, svc.Spec.Selector))
			case same != nil && same.desired() == 0:
				sf.Problem = "backend_scaled_to_zero"
				sf.Detail = fmt.Sprintf("no endpoints: %s %s (same name) is scaled to 0 replicas", same.Kind, same.Metadata.Name)
			case same != nil:
				sf.Problem = "backend_not_ready"
				sf.Detail = fmt.Sprintf("no endpoints: %s %s (same name) wants %d replicas, none Ready", same.Kind, same.Metadata.Name, same.desired())
			default:
				sf.Problem = "no_pods"
				sf.Detail = fmt.Sprintf("selector %s matches no pod (no workload of the same name)", sel)
			}
		default:
			if d, definite := portMismatch(svc, match); d != "" && definite {
				sf.Problem, sf.Detail = "port_mismatch", d
			} else if d != "" && eps > 0 {
				sf.Problem, sf.Detail = "port_suspect", d+fmt.Sprintf(" — but the Service has %d ready endpoints: declared container ports are documentation, the app may listen there anyway (informational, not a routing failure by itself)", eps)
			} else if d != "" {
				sf.Problem, sf.Detail = "port_mismatch", d
			} else if ready > 0 && eps == 0 && len(s.Slices) > 0 {
				sf.Problem = "no_ready_endpoints"
				sf.Detail = fmt.Sprintf("%d Ready pods match the selector %s, but the Service has no ready endpoint", ready, sel)
			} else if ready == 0 {
				sf.Problem = "backend_not_ready"
				sf.Detail = fmt.Sprintf("%d pods match the selector %s, none Ready", len(match), sel)
			}
		}
		if sf.Problem != "" {
			out = append(out, sf)
		}
	}
	return out
}

// labelText: the labels of a pod template for the selector's keys (what the selector would have to say).
func labelText(l, sel map[string]string) string {
	parts := []string{}
	for k := range sel {
		if v, ok := l[k]; ok {
			parts = append(parts, k+"="+v)
		} else {
			parts = append(parts, k+" (absent)")
		}
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

// portMismatch: a Service port whose targetPort is not the selected pods' port: a named targetPort no container
// declares, or a number that no container declares while they declare ports, or a number that is a port with another
// name while the containers have a port named like the Service port (http → the pods' metrics port, while they have http).
// portMismatch: how a Service port's targetPort disagrees with the selected containers' declared ports; definite =
// Kubernetes cannot route it at all (a named targetPort no container declares), else only the declarations disagree.
func portMismatch(svc Service, pods []Pod) (string, bool) {
	byName, byNum := map[string]int{}, map[int]string{}
	for _, p := range pods {
		for _, c := range p.Spec.Containers {
			for _, cp := range c.Ports {
				if cp.Name != "" {
					byName[cp.Name] = cp.ContainerPort
				}
				byNum[cp.ContainerPort] = cp.Name
			}
		}
	}
	if len(byNum) == 0 {
		return "", false // the pods declare no ports: nothing to compare
	}
	for _, sp := range svc.Spec.Ports {
		tp := sp.TargetPort
		if tp == nil {
			tp = float64(sp.Port)
		}
		switch v := tp.(type) {
		case string:
			if n, err := strconv.Atoi(v); err == nil {
				tp = float64(n)
			} else if _, ok := byName[v]; !ok {
				return fmt.Sprintf("port %s targets the named port %q, which no selected container declares (they declare %s)", portLabel(sp.Name, sp.Port), v, declared(byName, byNum)), true
			} else {
				continue
			}
		}
		n, ok := tp.(float64)
		if !ok {
			continue
		}
		num := int(n)
		name, declaredNum := byNum[num]
		switch {
		case !declaredNum:
			return fmt.Sprintf("port %s targets %d, which no selected container declares (they declare %s)", portLabel(sp.Name, sp.Port), num, declared(byName, byNum)), false
		case sp.Name != "" && name != "" && name != sp.Name:
			if want, has := byName[sp.Name]; has && want != num {
				return fmt.Sprintf("port %s targets %d, the pods' port %q; the pods' port %q is %d", portLabel(sp.Name, sp.Port), num, name, sp.Name, want), false
			}
		}
	}
	return "", false
}

func portLabel(name string, port int) string {
	if name == "" {
		return strconv.Itoa(port)
	}
	return fmt.Sprintf("%s (%d)", name, port)
}

func declared(byName map[string]int, byNum map[int]string) string {
	parts := []string{}
	for n, name := range byNum {
		if name != "" {
			parts = append(parts, fmt.Sprintf("%s %d", name, n))
		} else {
			parts = append(parts, strconv.Itoa(n))
		}
	}
	sort.Strings(parts)
	return strings.Join(parts, ", ")
}

// netpols: the NetworkPolicies changed since the lookback start, with the namespace's workloads they select and
// which of them may still reach those (ingress), as text.
func (s *Snapshot) netpols(since time.Time) []NetPolFacts {
	var out []NetPolFacts
	for _, np := range s.NetPols {
		at := np.Metadata.changedAt()
		if at.Before(since) {
			continue
		}
		var selected, all []string
		for _, w := range s.Workloads {
			all = append(all, w.Metadata.Name)
			if np.Spec.PodSelector.matches(w.Spec.Template.Metadata.Labels) {
				selected = append(selected, w.Metadata.Name)
			}
		}
		types := np.Spec.PolicyTypes
		if len(types) == 0 {
			types = []string{"Ingress"}
			if len(np.Spec.Egress) > 0 {
				types = append(types, "Egress")
			}
		}
		var b strings.Builder
		fmt.Fprintf(&b, "selects %s (podSelector %s), policyTypes %v", orNone(selected), np.Spec.PodSelector, types)
		for _, t := range types {
			if t != "Ingress" {
				continue
			}
			allowed := map[string]bool{}
			other := []string{}
			for _, r := range np.Spec.Ingress {
				if len(r.From) == 0 {
					other = append(other, "every source")
				}
				for _, pe := range r.From {
					switch {
					case pe.IPBlock != nil:
						other = append(other, "ipBlock "+pe.IPBlock.CIDR)
					case pe.NamespaceSelector != nil:
						other = append(other, "pods of namespaces "+pe.NamespaceSelector.String())
					case pe.PodSelector != nil:
						for _, w := range s.Workloads {
							if pe.PodSelector.matches(w.Spec.Template.Metadata.Labels) {
								allowed[w.Metadata.Name] = true
							}
						}
						other = append(other, "pods "+pe.PodSelector.String())
					}
				}
			}
			var denied []string
			for _, w := range all {
				if !allowed[w] && !contains(selected, w) {
					denied = append(denied, w)
				}
			}
			sort.Strings(denied)
			if len(np.Spec.Ingress) == 0 {
				b.WriteString("; ingress: none allowed (deny all)")
			} else {
				fmt.Fprintf(&b, "; ingress allowed from: %s", strings.Join(other, "; "))
			}
			if len(denied) > 0 && !contains(other, "every source") {
				fmt.Fprintf(&b, "; workloads of this namespace NOT allowed in (unless another policy allows them): %s", strings.Join(denied, ", "))
			}
		}
		out = append(out, NetPolFacts{Name: np.Metadata.Name, ChangedAt: at, Text: b.String()})
	}
	return out
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

func orNone(xs []string) string {
	if len(xs) == 0 {
		return "no workload of this namespace"
	}
	return strings.Join(xs, ", ")
}

// ---------------------------------------------------------------- output

// Labels: the target labels (see Label*).
func (f Facts) Labels() map[string]string {
	w := f.Workload
	classes := map[string]bool{}
	known := len(w.Unschedulable) > 0
	for _, u := range w.Unschedulable {
		for _, c := range u.Classes {
			classes[c] = true
		}
		if len(u.Classes) == 1 && u.Classes[0] == "other" {
			known = false
		}
	}
	cl := make([]string, 0, len(classes))
	for c := range classes {
		cl = append(cl, c)
	}
	sort.Strings(cl)
	out := map[string]string{
		LabelSeen:                "1",
		LabelPending:             strconv.Itoa(w.Pending),
		LabelUnschedulable:       strconv.Itoa(len(w.Unschedulable)),
		LabelUnschedulableKnown:  b01(known),
		LabelUnschedulableReason: orNoneJoin(cl),
		LabelCreateFailed:        or(w.CreateFailed, "none"),
		LabelCreateQuota:         b01(w.CreateFailed == "quota"),
		LabelInitBlocked:         strconv.Itoa(len(w.Init)),
		LabelBlocked:             strconv.Itoa(blockedPodCount(w)),
		LabelBlockedReason:       orNoneJoin(w.BlockedClasses),
		LabelHPA:                 "none",
		LabelHPAMax:              "",
		LabelHPAAtMax:            "0",
	}
	if h := f.HPA; h != nil {
		out[LabelHPA], out[LabelHPAMax], out[LabelHPAAtMax] = h.Name, strconv.Itoa(h.Max), b01(h.AtMax())
	}
	var mis []string
	for _, s := range f.Services {
		if s.Misrouted() && s.Recent {
			mis = append(mis, s.Name)
		}
	}
	out[LabelPodMutated] = strconv.Itoa(w.NMutated)
	out[LabelSvcMisrouted], out[LabelSvcMisroutedNames] = strconv.Itoa(len(mis)), orNoneJoin(mis)
	var sus []string
	for _, s := range f.Services {
		if s.Problem == "port_suspect" && s.Recent {
			sus = append(sus, s.Name)
		}
	}
	out[LabelSvcPortSuspect], out[LabelSvcPortSuspectName] = strconv.Itoa(len(sus)), "none"
	if len(sus) == 1 {
		out[LabelSvcPortSuspectName] = sus[0]
	}
	if f.DriftChecked {
		rd := f.RecentDrift()
		var objs []string
		for _, d := range rd {
			objs = append(objs, d.Kind+"/"+d.Name)
		}
		out[LabelDrift], out[LabelDriftObjects] = strconv.Itoa(len(rd)), orNoneJoin(objs)
		if n := len(f.RecentEnvChanges()); n > 0 { // only when there are some: other incidents' context stays as it was
			out[LabelEnvChanged] = strconv.Itoa(n) // not part of drift: no resync is derived from it
		}
		envDrift := 0
		for _, d := range rd {
			envDrift += len(d.EnvVars)
		}
		if envDrift > 0 { // lab tier only (drift_env_lab.go)
			out[LabelDriftEnv] = strconv.Itoa(envDrift)
		}
		out[LabelDriftKind], out[LabelDriftName], out[LabelDriftDiffs] = "", "", ""
		out[LabelDriftUndeclared] = ""
		rs := f.RecentStrays()
		var so []string
		for i, x := range rs {
			if i < strayMax {
				so = append(so, x.String())
			}
		}
		out[LabelStray], out[LabelStrayObjects] = strconv.Itoa(len(rs)), orNoneJoin(so)
		if len(rd) == 1 {
			out[LabelDriftKind], out[LabelDriftName] = rd[0].Kind, rd[0].Name
			out[LabelDriftDiffs] = truncate(strings.Join(rd[0].Diffs, "; "), 200)
			out[LabelDriftUndeclared] = strings.Join(rd[0].Undeclared, "+")
		}
	}
	if f.Cluster != nil {
		f.Cluster.labels(out)
	}
	return out
}

// Notable: anything abnormal to tell the diagnoser.
func (f Facts) Notable() bool {
	return f.notableWithoutStrays() || len(f.RecentStrays()) > 0 || f.Cluster.notable()
}

func (f Facts) notableWithoutStrays() bool {
	return f.Workload.troubled() || f.Workload.DNS != "" || f.HPA.AtMax() || len(f.Others) > 0 || len(f.Services) > 0 || len(f.NetPols) > 0 ||
		len(f.RecentDrift()) > 0 || len(f.RecentEnvChanges()) > 0
}

// Text: the abnormal facts for the AI (document k8s_state).
func (f Facts) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Kubernetes API state of namespace %s now (read-only `kubectl get`; only what is abnormal is listed; not re-checkable with PromQL — "+
		"claims must still be queries: use kube-state-metrics for the same facts, e.g. kube_pod_status_unschedulable, kube_pod_status_phase, "+
		"kube_deployment_status_condition, kube_endpointslice_endpoints, kube_horizontalpodautoscaler_status_current_replicas, kube_pod_init_container_status_*):\n", f.Namespace)
	writeWorkload := func(w WorkloadFacts, title string) {
		if !w.troubled() && w.DNS == "" {
			return
		}
		fmt.Fprintf(&b, "%s %s %s: %d desired, %d ready, %d Pending\n", title, w.Kind, w.Name, w.Desired, w.Ready, w.Pending)
		for _, u := range w.Unschedulable {
			fmt.Fprintf(&b, "  pod %s cannot be scheduled [%s]: %s\n", u.Pod, strings.Join(u.Classes, ", "), u.Detail)
		}
		if w.CreateFailed != "" {
			fmt.Fprintf(&b, "  pods cannot be created [%s]: %s\n", w.CreateFailed, w.CreateMessage)
		}
		for _, u := range w.Init {
			fmt.Fprintf(&b, "  pod %s not initialized: %s\n", u.Pod, u.Detail)
		}
		for _, u := range w.Config {
			fmt.Fprintf(&b, "  pod %s cannot start a container: %s\n", u.Pod, u.Detail)
		}
		for _, m := range w.Mutated {
			fmt.Fprintf(&b, "  pod %s: changed in place — its container image is not its ReplicaSet template's (a pod_mutated fact: not a rollout, not a repository change)\n", m)
		}
		if w.DNS != "" {
			fmt.Fprintf(&b, "  %s\n", w.DNS)
		}
		used := 0
		for i, u := range w.Blocked {
			if used += len(u.Detail); used > blockedBudget {
				fmt.Fprintf(&b, "  (+%d more blocked-pod lines left out)\n", len(w.Blocked)-i)
				break
			}
			fmt.Fprintf(&b, "  %s\n", u.Detail)
		}
		for _, e := range w.Events {
			fmt.Fprintf(&b, "  event: %s\n", e)
		}
	}
	writeWorkload(f.Workload, "Target")
	if h := f.HPA; h.AtMax() {
		fmt.Fprintf(&b, "HPA %s scales the target: min %d, max %d, current %d, desired %d", h.Name, h.Min, h.Max, h.Current, h.Desired)
		if h.Limited != "" {
			fmt.Fprintf(&b, ", ScalingLimited (%s)", h.Limited)
		}
		b.WriteString(". It is at its maxReplicas and wants more: the HPA owns the replica count (replicas in the manifest are overridden), " +
			"so more replicas need a higher maxReplicas of the HPA — a human change, not set-replicas.\n")
	}
	for _, o := range f.Others {
		writeWorkload(o, "Other workload")
	}
	for _, s := range f.Services {
		recent := ""
		if s.Recent {
			recent = fmt.Sprintf(" — the Service was changed at %s, shortly before the symptom", s.ChangedAt.UTC().Format(time.RFC3339))
		}
		fmt.Fprintf(&b, "Service %s [%s]: %s%s\n", s.Name, s.Problem, s.Detail, recent)
	}
	for _, n := range f.NetPols {
		fmt.Fprintf(&b, "NetworkPolicy %s (changed %s, shortly before the symptom): %s\n", n.Name, n.ChangedAt.UTC().Format(time.RFC3339), n.Text)
	}
	for _, d := range f.RecentDrift() {
		when := ""
		if !d.ChangedAt.IsZero() {
			when = fmt.Sprintf(", last written %s", d.ChangedAt.UTC().Format(time.RFC3339))
		}
		diffs := make([]string, len(d.Diffs))
		for i, x := range d.Diffs {
			diffs[i] = x + d.Notes[x] // the harmless values of an env change counted as drift (nil Notes: nothing added)
		}
		fmt.Fprintf(&b, "Drift: %s %s differs from the gitops repository's desired state (an out-of-band change%s): %s\n",
			d.Kind, d.Name, when, strings.Join(diffs, "; "))
	}
	for _, e := range f.evidenceEnvChanges() {
		b.WriteString(e.Line() + "\n")
	}
	for _, l := range f.strayLines(f.notableWithoutStrays()) {
		b.WriteString(l + "\n")
	}
	for _, l := range f.Cluster.lines(f.Namespace) {
		b.WriteString(l + "\n")
	}
	b.WriteString("How to read it: an object listed as Stray exists in the cluster but is not declared by the repository (made by hand or left " +
		"behind): judge whether what it runs explains the symptom (CPU, memory, connections, locks, restarts); deleting it is a human action. " +
		"A pod that is scheduled but blocked (ContainerCreating with FailedMount: a ConfigMap / Secret / PVC the pod " +
		"references is missing; ErrImagePull / ImagePullBackOff: the image cannot be pulled) is stuck on its own configuration, not on a dependency — " +
		"the event message names the object. An unschedulable pod's scheduler message names the cause (PVC missing, node selector / affinity, " +
		"insufficient resources, taints) — category scheduling_failure; pods that cannot be created because of a ResourceQuota are " +
		"scheduling_failure too (a quota change, made by a human). A Service whose selector or targetPort does not reach the Ready pods of " +
		"its workload makes every caller fail although the callee itself is healthy (network_issue: the Service definition), unlike a " +
		"backend that is scaled to zero / not ready (dependency_failure). A NetworkPolicy or dnsPolicy None that keeps a workload from " +
		"reaching its dependency is network_issue. An init container that crashes or hangs keeps the pod from starting: read its command — " +
		"waiting for a dependency points at that dependency, a bad command / configuration is crash_loop_bad_config. A drift is a live object " +
		"changed outside gitops (kubectl scale / edit / patch) that no longer matches what the repository declares — category config_drift: " +
		"the fix restores the declared state (resync); changing the repository would not help, it already says the right thing.")
	if len(f.RecentEnvChanges()) > 0 && len(f.evidenceEnvChanges()) == 0 { // lab tier: the env changes are in the Drift line
		b.WriteString(" An env value in the Drift line (\"env … differs from the repository\") was set outside gitops (kubectl set env / edit): " +
			"read what the variable controls (a timeout, a work time, a pool size, an address) — when that explains the symptom, the cause is " +
			"that live change, category config_drift, origin a live edit.")
	} else if len(f.RecentEnvChanges()) > 0 { // only beside the facts it explains: no new text in other incidents' context
		b.WriteString(" An env value that differs from the repository (\"Env changed live\") was set outside gitops (kubectl set env / edit): " +
			"read what the variable controls (a timeout, a work time, a pool size, an address) — when that explains the symptom, the cause is " +
			"that live change, category config_drift, origin a live edit.")
	}
	b.WriteString("\n")
	return b.String()
}

var secretRe = regexp.MustCompile(`(?i)((?:password|passwd|pwd|token|secret|apikey|api_key)\s*[=:]\s*)\S+|(://[^:/@\s]+:)[^@\s]+@`)

// redact: no credential-looking values in the text (commands, messages).
func redact(s string) string {
	return secretRe.ReplaceAllStringFunc(s, func(m string) string {
		sm := secretRe.FindStringSubmatch(m)
		if sm[1] != "" {
			return sm[1] + "***"
		}
		return sm[2] + "***@"
	})
}

func truncate(s string, n int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func b01(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

func or(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

func orNoneJoin(xs []string) string {
	if len(xs) == 0 {
		return "none"
	}
	return strings.Join(xs, "+")
}

// Undeclared: the fields of kind/name that are live and not declared by the repository right now (the re-check after a
// resync that had to remove fields set out of band). Needs Desired.
func (p *Provider) Undeclared(ctx context.Context, s contract.Symptom, kind, name string) ([]string, error) {
	ns := s.Target.Namespace
	if p.Desired == nil || !dnsRe.MatchString(ns) {
		return nil, fmt.Errorf("kubestate: no desired state to compare with")
	}
	objs, err := p.Get.Get(ctx, ns, Kinds...)
	if err != nil {
		return nil, fmt.Errorf("kubestate: %w", err)
	}
	snap, err := Parse(objs, nil)
	if err != nil {
		return nil, fmt.Errorf("kubestate: %w", err)
	}
	snap.Appliers, snap.Ignore = p.Appliers, p.IgnoreManagers
	desired, err := p.Desired(ctx, s)
	if err != nil {
		return nil, fmt.Errorf("kubestate: desired: %w", err)
	}
	for _, f := range snap.Drift(desired, time.Time{}) {
		if f.Kind == kind && f.Name == name {
			return f.Undeclared, nil
		}
	}
	return nil, nil
}

// blockedPodCount: the pods in the blocked groups (the "+N more" line carries no pod).
func blockedPodCount(w WorkloadFacts) int {
	n := 0
	for _, u := range w.Blocked {
		n += u.Count
	}
	return n
}
