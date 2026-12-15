package kubestate

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Outside the namespace (the stray_cluster part, 2026-12-14; since 2026-12-15 by data class: on for synthetic data,
// opt-in for personal / production, safety_policy.cluster_wide_reads). The stray check (stray.go) and every other
// fact of this provider look at the target's namespace only. Two kinds of objects outside it can still be the cause:
//
//   - a workload or Job in another namespace that nobody declared, made shortly before the symptom, that takes the
//     capacity the namespace's pods need (a leftover backfill Job whose pods fill the nodes: the namespace's new pods
//     stay Pending "Too many pods" / "Insufficient cpu"). Listed only when a pod of the namespace cannot be scheduled
//     for capacity (class insufficient_resources): that is the one way such an object reaches into another namespace,
//     and the gate keeps the objects other teams make every day out of unrelated incidents;
//   - a cluster-level admission object (a ValidatingAdmissionPolicy and its binding, a validating / mutating webhook
//     configuration) written shortly before the symptom whose namespace selector takes in the namespace: it can refuse
//     writes the namespace's controllers make (EndpointSlices, pods) while every pod is healthy.
//
// Foreign workloads use the stray rules without a desired state (none is known for other namespaces): owned by
// nobody, written by no gitops applier (kube_state.appliers), not in a system namespace (kube-*), created after the
// lookback start. Admission objects are listed whoever wrote them (a platform team applies them with kubectl as often
// as with a controller): what matters is that one changed shortly before and that it applies here.
//
// Read-only and bounded: up to three extra `kubectl get` calls per enrichment (workloads of all namespaces; namespaces
// and webhook configurations; admission policies and bindings), each allowed to fail on its own (RBAC, an API server
// without ValidatingAdmissionPolicy): that part is then left out and logged once. At most clusterMax objects of each
// kind in the text, summaries cut and redacted.
const clusterMax = 5

// Cluster-wide kinds (one call each).
var (
	ClusterWorkloadKinds = []string{"deployments.apps", "statefulsets.apps", "daemonsets.apps", "jobs.batch", "cronjobs.batch"}
	ClusterHookKinds     = []string{"namespaces", "validatingwebhookconfigurations.admissionregistration.k8s.io",
		"mutatingwebhookconfigurations.admissionregistration.k8s.io"}
	ClusterPolicyKinds = []string{"validatingadmissionpolicies.admissionregistration.k8s.io",
		"validatingadmissionpolicybindings.admissionregistration.k8s.io"}
)

// Labels written only with the stray_cluster part (absent otherwise: the labels as before).
const (
	LabelForeign        = "remedy_k8s_foreign"         // foreign workloads listed (see the package comment of cluster.go)
	LabelForeignObjects = "remedy_k8s_foreign_objects" // them, <Kind>/<namespace>/<name> "+"-joined, at most 5 ("none")
	LabelAdmission      = "remedy_k8s_admission"       // admission objects changed shortly before that apply to the namespace
	LabelAdmissionObjs  = "remedy_k8s_admission_objects"
)

// ClusterGetter: read-only access across namespaces (`kubectl get <kinds> -A -o json`); cluster-level kinds are
// returned as they are. A Getter without it gets no cluster-wide facts.
type ClusterGetter interface {
	GetCluster(ctx context.Context, kinds ...string) ([]byte, error)
}

// ForeignFinding: a workload in another namespace that nobody declared, made shortly before the symptom.
type ForeignFinding struct {
	Namespace, Kind, Name string
	Pods                  int    // pods it runs now (from its status)
	Summary               string // what it runs, cut and redacted
	CreatedAt             time.Time
	By                    string
}

func (f ForeignFinding) String() string { return f.Kind + "/" + f.Namespace + "/" + f.Name }

// AdmissionFinding: a cluster-level admission object changed shortly before the symptom that applies to the namespace.
type AdmissionFinding struct {
	Kind, Name string
	Scope      string // how it takes in the namespace
	Summary    string // what it matches / says, cut and redacted
	ChangedAt  time.Time
	By         string
}

func (a AdmissionFinding) String() string { return a.Kind + "/" + a.Name }

// ClusterFacts: the facts from outside the namespace (nil = the stray_cluster part is off).
type ClusterFacts struct {
	Foreign   []ForeignFinding
	NForeign  int // before the cut
	Admission []AdmissionFinding
	NAdm      int
}

func (c *ClusterFacts) notable() bool {
	return c != nil && (len(c.Foreign) > 0 || len(c.Admission) > 0)
}

// clusterObj: the fields read from any object of the cluster-wide kinds.
type clusterObj struct {
	Kind     string `json:"kind"`
	Metadata struct {
		meta
		Namespace string `json:"namespace"`
	} `json:"metadata"`
	Spec   json.RawMessage `json:"spec"`
	Status struct {
		Replicas               int `json:"replicas"`
		Active                 int `json:"active"`
		CurrentNumberScheduled int `json:"currentNumberScheduled"`
	} `json:"status"`
	Webhooks []struct {
		Name              string          `json:"name"`
		FailurePolicy     string          `json:"failurePolicy"`
		NamespaceSelector *labelSelector  `json:"namespaceSelector"`
		Rules             []admissionRule `json:"rules"`
	} `json:"webhooks"`
}

type admissionRule struct {
	Operations []string `json:"operations"`
	Resources  []string `json:"resources"`
}

func parseCluster(b []byte) ([]clusterObj, error) {
	var list struct {
		Items []clusterObj `json:"items"`
	}
	if err := json.Unmarshal(b, &list); err != nil {
		return nil, err
	}
	return list.Items, nil
}

// systemNamespace: namespaces of the cluster itself.
func systemNamespace(ns string) bool { return strings.HasPrefix(ns, "kube-") }

// capacityBlocked: a pod of the namespace cannot be scheduled for capacity.
func (f Facts) capacityBlocked() bool {
	for _, w := range append([]WorkloadFacts{f.Workload}, f.Others...) {
		for _, u := range w.Unschedulable {
			if contains(u.Classes, "insufficient_resources") {
				return true
			}
		}
	}
	return false
}

// clusterFacts reads and analyses the objects outside the namespace (Provider.ClusterWide).
func (p *Provider) clusterFacts(ctx context.Context, cg ClusterGetter, snap *Snapshot, f Facts, since time.Time) *ClusterFacts {
	c := &ClusterFacts{}
	get := func(kinds []string) []clusterObj {
		b, err := cg.GetCluster(ctx, kinds...)
		if err == nil {
			var objs []clusterObj
			if objs, err = parseCluster(b); err == nil {
				return objs
			}
		}
		if _, done := p.warned.LoadOrStore("cluster "+kinds[0], true); !done {
			slog.Warn("kube_state stray_cluster: this part is left out", "kinds", strings.Join(kinds, ","), "err", err)
		}
		return nil
	}
	if f.capacityBlocked() {
		c.Foreign, c.NForeign = snap.foreign(get(ClusterWorkloadKinds), f.Namespace, since)
	}
	hooks := get(ClusterHookKinds)
	var nsLabels map[string]string
	for _, o := range hooks {
		if o.Kind == "Namespace" && o.Metadata.Name == f.Namespace {
			nsLabels = o.Metadata.Labels
		}
	}
	if nsLabels == nil { // the namespace's own name label is always there (Kubernetes ≥ 1.21)
		nsLabels = map[string]string{"kubernetes.io/metadata.name": f.Namespace}
	}
	c.Admission, c.NAdm = admission(append(hooks, get(ClusterPolicyKinds)...), nsLabels, since)
	return c
}

// foreign: the workloads of other namespaces that are foreign (see the file comment), most pods first.
func (s *Snapshot) foreign(objs []clusterObj, namespace string, since time.Time) ([]ForeignFinding, int) {
	var out []ForeignFinding
	for _, o := range objs {
		m := o.Metadata
		if m.Namespace == "" || m.Namespace == namespace || systemNamespace(m.Namespace) || len(m.OwnerReferences) > 0 ||
			m.DeletionTimestamp != nil || !m.CreationTimestamp.After(since) {
			continue
		}
		by, applied := s.creator(m.meta)
		if applied {
			continue
		}
		var sp struct {
			Replicas    *int `json:"replicas"`
			Parallelism *int `json:"parallelism"`
			Schedule    string
			Template    struct {
				Spec podSpec `json:"spec"`
			} `json:"template"`
			JobTemplate struct {
				Spec struct {
					Template struct {
						Spec podSpec `json:"spec"`
					} `json:"template"`
				} `json:"spec"`
			} `json:"jobTemplate"`
		}
		_ = json.Unmarshal(o.Spec, &sp)
		ff := ForeignFinding{Namespace: m.Namespace, Kind: o.Kind, Name: m.Name, CreatedAt: m.CreationTimestamp, By: by}
		var sum string
		switch o.Kind {
		case "Job":
			ff.Pods = o.Status.Active
			par := 1
			if sp.Parallelism != nil {
				par = *sp.Parallelism
			}
			sum = fmt.Sprintf("parallelism %d, %d active pods, %s", par, ff.Pods, runs(sp.Template.Spec))
		case "CronJob":
			sum = fmt.Sprintf("schedule %q, %s", sp.Schedule, runs(sp.JobTemplate.Spec.Template.Spec))
		case "DaemonSet":
			ff.Pods = o.Status.CurrentNumberScheduled
			sum = fmt.Sprintf("%d pods (one per node), %s", ff.Pods, runs(sp.Template.Spec))
		case "Deployment", "StatefulSet":
			ff.Pods = o.Status.Replicas
			want := 1
			if sp.Replicas != nil {
				want = *sp.Replicas
			}
			sum = fmt.Sprintf("%d replicas (%d pods), %s", want, ff.Pods, runs(sp.Template.Spec))
		default:
			continue
		}
		ff.Summary = truncate(sum, straySummaryLen)
		out = append(out, ff)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Pods != out[j].Pods {
			return out[i].Pods > out[j].Pods
		}
		return out[i].String() < out[j].String()
	})
	n := len(out)
	if n > clusterMax {
		out = out[:clusterMax]
	}
	return out, n
}

// admission: admission objects written after since that take in a namespace with these labels.
func admission(objs []clusterObj, nsLabels map[string]string, since time.Time) ([]AdmissionFinding, int) {
	policies := map[string]clusterObj{}
	for _, o := range objs {
		if o.Kind == "ValidatingAdmissionPolicy" {
			policies[o.Metadata.Name] = o
		}
	}
	scope := func(sel *labelSelector) (string, bool) {
		if sel == nil || (len(sel.MatchLabels) == 0 && len(sel.MatchExpressions) == 0) {
			return "every namespace", true
		}
		if !sel.matches(nsLabels) {
			return "", false
		}
		return "namespace selector " + sel.String(), true
	}
	var out []AdmissionFinding
	for _, o := range objs {
		m := o.Metadata
		changed := m.changedAt()
		by, _ := lastWriter(m.meta)
		switch o.Kind {
		case "ValidatingAdmissionPolicyBinding":
			var sp struct {
				PolicyName        string   `json:"policyName"`
				ValidationActions []string `json:"validationActions"`
				MatchResources    *struct {
					NamespaceSelector *labelSelector `json:"namespaceSelector"`
				} `json:"matchResources"`
			}
			_ = json.Unmarshal(o.Spec, &sp)
			pol, havePol := policies[sp.PolicyName]
			if pc := pol.Metadata.changedAt(); havePol && pc.After(changed) {
				changed = pc
			}
			if !changed.After(since) {
				continue
			}
			var sel *labelSelector
			if sp.MatchResources != nil {
				sel = sp.MatchResources.NamespaceSelector
			}
			sc, ok := scope(sel)
			if !ok {
				continue
			}
			sum := fmt.Sprintf("binds policy %s (actions %s)", sp.PolicyName, strings.Join(sp.ValidationActions, ","))
			if havePol {
				sum += "; " + policySummary(pol.Spec)
			}
			out = append(out, AdmissionFinding{Kind: o.Kind, Name: m.Name, Scope: sc, Summary: truncate(redact(sum), straySummaryLen), ChangedAt: changed, By: by})
		case "ValidatingWebhookConfiguration", "MutatingWebhookConfiguration":
			if !changed.After(since) {
				continue
			}
			var parts []string
			sc := ""
			for _, w := range o.Webhooks {
				s, ok := scope(w.NamespaceSelector)
				if !ok {
					continue
				}
				if sc == "" {
					sc = s
				}
				parts = append(parts, fmt.Sprintf("webhook %s on %s (failurePolicy %s)", w.Name, rulesText(w.Rules), or(w.FailurePolicy, "Fail")))
			}
			if len(parts) == 0 {
				continue
			}
			out = append(out, AdmissionFinding{Kind: o.Kind, Name: m.Name, Scope: sc, Summary: truncate(redact(strings.Join(parts, "; ")), straySummaryLen),
				ChangedAt: changed, By: by})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].ChangedAt.Equal(out[j].ChangedAt) {
			return out[i].ChangedAt.After(out[j].ChangedAt)
		}
		return out[i].String() < out[j].String()
	})
	n := len(out)
	if n > clusterMax {
		out = out[:clusterMax]
	}
	return out, n
}

// policySummary: what a ValidatingAdmissionPolicy matches and its first validation's message.
func policySummary(spec json.RawMessage) string {
	var sp struct {
		FailurePolicy    string `json:"failurePolicy"`
		MatchConstraints struct {
			ResourceRules []admissionRule `json:"resourceRules"`
		} `json:"matchConstraints"`
		Validations []struct {
			Message string `json:"message"`
		} `json:"validations"`
	}
	_ = json.Unmarshal(spec, &sp)
	out := "matches " + rulesText(sp.MatchConstraints.ResourceRules) + ", failurePolicy " + or(sp.FailurePolicy, "Fail")
	if len(sp.Validations) > 0 && sp.Validations[0].Message != "" {
		out += fmt.Sprintf(", message %q", truncate(sp.Validations[0].Message, 80))
	}
	return out
}

func rulesText(rules []admissionRule) string {
	var parts []string
	for _, r := range rules {
		parts = append(parts, strings.Join(r.Operations, "/")+" "+strings.Join(r.Resources, ","))
	}
	if len(parts) == 0 {
		return "(nothing listed)"
	}
	return strings.Join(parts, "; ")
}

// lastWriter: the field manager of the newest write ("" = unknown).
func lastWriter(m meta) (string, time.Time) {
	var by string
	var at time.Time
	for _, e := range m.ManagedFields {
		if e.Time != nil && !e.Time.Before(at) {
			by, at = e.Manager, *e.Time
		}
	}
	return by, at
}

// clusterLabels: the labels of the cluster-wide facts.
func (c *ClusterFacts) labels(out map[string]string) {
	var fo, ao []string
	for _, x := range c.Foreign {
		fo = append(fo, x.String())
	}
	for _, x := range c.Admission {
		ao = append(ao, x.String())
	}
	out[LabelForeign], out[LabelForeignObjects] = strconv.Itoa(c.NForeign), orNoneJoin(fo)
	out[LabelAdmission], out[LabelAdmissionObjs] = strconv.Itoa(c.NAdm), orNoneJoin(ao)
}

// lines: the cluster-wide facts for Facts.Text (nothing when there are none).
func (c *ClusterFacts) lines(namespace string) []string {
	if !c.notable() {
		return nil
	}
	var out []string
	for _, x := range c.Foreign {
		by := ""
		if x.By != "" {
			by = ", created by " + x.By
		}
		out = append(out, fmt.Sprintf("Foreign: %s %s in namespace %s (another namespace; owned by nobody, written by no gitops applier, created %s, "+
			"shortly before the symptom%s): %s", x.Kind, x.Name, x.Namespace, x.CreatedAt.UTC().Format(time.RFC3339), by, x.Summary))
	}
	if c.NForeign > len(c.Foreign) {
		out = append(out, fmt.Sprintf("+%d more foreign objects", c.NForeign-len(c.Foreign)))
	}
	for _, x := range c.Admission {
		by := ""
		if x.By != "" {
			by = " by " + x.By
		}
		out = append(out, fmt.Sprintf("Admission: cluster-level %s %s applies to namespace %s (%s); written %s%s, shortly before the symptom: %s",
			x.Kind, x.Name, namespace, x.Scope, x.ChangedAt.UTC().Format(time.RFC3339), by, x.Summary))
	}
	if c.NAdm > len(c.Admission) {
		out = append(out, fmt.Sprintf("+%d more admission objects", c.NAdm-len(c.Admission)))
	}
	out = append(out, "How to read the Foreign / Admission lines: they are outside this namespace. A Foreign object takes node capacity the "+
		"namespace's Pending pods need when its pods fill the nodes (the scheduler message says Too many pods / Insufficient …); an Admission "+
		"object can refuse writes this namespace's controllers make (EndpointSlices, pods) while every pod is healthy — look for its message in "+
		"the Warning events. Removing or changing either is a human action.")
	return out
}
