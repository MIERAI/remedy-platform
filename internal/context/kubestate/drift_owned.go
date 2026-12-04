package kubestate

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Out-of-band writes. Value first: a field the repository declares is compared by value (drift.go) and never
// attributed to a manager. The value comparison only sees fields the repository declares, so a field added live
// — a nodeSelector, an affinity, a toleration, an env var, a probe — is invisible to it. managedFields says who wrote
// each field: a field that matters for behaviour, owned by a manager other than the gitops applier and not by the
// cluster's own controllers, was changed out of band.
//
//	workloads   replicas (not when an HPA scales the workload); pod template: nodeSelector, affinity, tolerations; per container: image, env (per variable), resources
//	            (per quantity), liveness / readiness / startup probes; a container the repository does not declare
//	Service     selector; a port the repository does not declare
//
// Not drift: writes through the status subresource, replicas of an HPA-scaled workload, the managers in Ignore (controllers,
// the scheduler, kubelet), defaulted fields (the API server's defaults have no manager), and what a mutating webhook
// adds during the applier's own request (it is recorded under the applier). Fields the value comparison already
// reports are not repeated.
//
// The fix stays a resync (re-apply the declared state). Whether a re-apply removes an ADDED field depends on the
// applier: a replacing / pruning sync does, a three-way merge may keep a field it never declared — the finding says
// so, and verification decides.

// managedEntry: one metadata.managedFields entry.
type managedEntry struct {
	Manager     string          `json:"manager"`
	Operation   string          `json:"operation"`
	Subresource string          `json:"subresource"`
	Time        *time.Time      `json:"time"`
	FieldsV1    json.RawMessage `json:"fieldsV1"`
}

// DefaultAppliers: field managers of GitOps controllers (Argo CD, Flux). Not kubectl apply or the helm CLI: that is
// how a human changes things out of band. An environment that deploys with them names its own (kube_state.appliers).
var DefaultAppliers = []string{"argocd-controller", "argocd-application-controller", "argocd-server",
	"kustomize-controller", "helm-controller", "flux", "flux-client-side-apply"}

// DefaultIgnoredManagers: the cluster's own writers.
var DefaultIgnoredManagers = []string{"kube-controller-manager", "kube-scheduler", "kubelet", "kube-apiserver"}

func (s *Snapshot) outOfBand(e managedEntry) bool {
	// the scale subresource is how kubectl scale writes replicas (an HPA writes it too, as an ignored manager)
	if (e.Subresource != "" && e.Subresource != "scale") || e.Manager == "" || (e.Operation != "Update" && e.Operation != "Apply") {
		return false
	}
	appliers, ignore := s.Appliers, s.Ignore
	if appliers == nil {
		appliers = DefaultAppliers
	}
	if ignore == nil {
		ignore = DefaultIgnoredManagers
	}
	for _, m := range append(append([]string(nil), appliers...), ignore...) {
		if e.Manager == m {
			return false
		}
	}
	return true
}

type fieldSet map[string]any

func (f fieldSet) sub(path ...string) fieldSet {
	cur := f
	for _, p := range path {
		n, ok := cur[p].(map[string]any)
		if !ok {
			return nil
		}
		cur = n
	}
	return cur
}

func (f fieldSet) has(k string) bool { _, ok := f[k]; return ok }

// keyed: the values of the "k:{...}" members of f by field (e.g. name of k:{"name":"api"}), sorted.
func (f fieldSet) keyed(field string) []string {
	var out []string
	for k := range f {
		if !strings.HasPrefix(k, "k:") {
			continue
		}
		var m map[string]any
		if json.Unmarshal([]byte(k[2:]), &m) == nil && m[field] != nil {
			out = append(out, fmt.Sprint(m[field]))
		}
	}
	sort.Strings(out)
	return out
}

func (f fieldSet) keyedSub(field, value string) fieldSet {
	for k := range f {
		if !strings.HasPrefix(k, "k:") {
			continue
		}
		var m map[string]any
		if json.Unmarshal([]byte(k[2:]), &m) == nil && fmt.Sprint(m[field]) == value {
			return f.sub(k)
		}
	}
	return nil
}

func mapOf(v any) map[string]any { m, _ := v.(map[string]any); return m }

// named: the element of a declared list with this name (containers, env).
func named(list any, name string) map[string]any {
	l, _ := list.([]any)
	for _, x := range l {
		if m := mapOf(x); m != nil && fmt.Sprint(m["name"]) == name {
			return m
		}
	}
	return nil
}

// ownedDrift adds the out-of-band writes of one desired object's live counterpart to f.
func (s *Snapshot) ownedDrift(kind, name string, desired map[string]any, f *DriftFinding, hpa bool) {
	var m *meta
	var liveReplicas *int
	switch kind {
	case "Deployment", "StatefulSet":
		for i := range s.Workloads {
			if s.Workloads[i].Kind == kind && s.Workloads[i].Metadata.Name == name {
				m, liveReplicas = &s.Workloads[i].Metadata, s.Workloads[i].Spec.Replicas
			}
		}
	case "Service":
		for i := range s.Services {
			if s.Services[i].Metadata.Name == name {
				m = &s.Services[i].Metadata
			}
		}
	}
	if m == nil {
		return
	}
	already := strings.Join(f.Diffs, "\n")
	add := func(e managedEntry, what string, declared bool) {
		if declared || strings.Contains(already, what+" ") {
			// a declared field is the value comparison's: equal to the repository is never drift, whoever wrote it
			// (an applier switch, CSA → SSA, moves ownership without changing a value)
			return
		}
		f.Diffs = append(f.Diffs, fmt.Sprintf("%s set out of band by %s (not in the repository; a re-apply may keep a field it never declared)", what, e.Manager))
		field := what
		if strings.HasPrefix(what, "replicas ") {
			field = "replicas"
		}
		f.Undeclared = append(f.Undeclared, field)
		already += "\n" + what + " "
		if e.Time != nil && e.Time.After(f.ChangedAt) {
			f.ChangedAt = *e.Time
		}
	}
	dspec := mapOf(desired["spec"])
	for _, e := range m.ManagedFields {
		if !s.outOfBand(e) || len(e.FieldsV1) == 0 {
			continue
		}
		var fs fieldSet
		if json.Unmarshal(e.FieldsV1, &fs) != nil {
			continue
		}
		if kind == "Service" {
			spec := fs.sub("f:spec")
			if spec.has("f:selector") {
				add(e, "selector", dspec["selector"] != nil)
			}
			for _, p := range spec.sub("f:ports").keyed("port") {
				declared := false
				for _, dp := range func() []any { l, _ := dspec["ports"].([]any); return l }() {
					if fmt.Sprint(mapOf(dp)["port"]) == p {
						declared = true
					}
				}
				if !declared {
					add(e, "port "+p, false)
				}
			}
			continue
		}
		if e.Subresource == "scale" || fs.sub("f:spec").has("f:replicas") {
			// replicas set by hand (kubectl scale / edit / patch): drift unless an HPA scales the workload; when the
			// repository does not declare replicas, its value is the default 1
			if !hpa && fs.sub("f:spec").has("f:replicas") && dspec["replicas"] == nil && liveReplicas != nil && *liveReplicas != 1 {
				add(e, fmt.Sprintf("replicas %d (repository default 1)", *liveReplicas), false) // declared: the value comparison
			}
			if e.Subresource == "scale" {
				continue
			}
		}
		pod := fs.sub("f:spec", "f:template", "f:spec")
		dpod := mapOf(mapOf(dspec["template"])["spec"])
		for _, k := range []string{"nodeSelector", "affinity", "tolerations"} {
			if pod.has("f:" + k) {
				add(e, k, dpod[k] != nil)
			}
		}
		cs := pod.sub("f:containers")
		for _, cname := range cs.keyed("name") {
			c := cs.keyedSub("name", cname)
			dc := named(dpod["containers"], cname)
			if dc == nil {
				add(e, "container "+cname, false)
				continue
			}
			if c.has("f:image") && dc["image"] == nil {
				add(e, "container "+cname+" image", false)
			}
			for _, v := range c.sub("f:env").keyed("name") {
				add(e, "container "+cname+" env "+v, named(dc["env"], v) != nil)
			}
			res := mapOf(dc["resources"])
			for _, rk := range []string{"limits", "requests"} {
				var qs []string
				for q := range c.sub("f:resources", "f:"+rk) {
					if strings.HasPrefix(q, "f:") {
						qs = append(qs, strings.TrimPrefix(q, "f:"))
					}
				}
				sort.Strings(qs)
				for _, q := range qs {
					if mapOf(res[rk])[q] == nil {
						add(e, fmt.Sprintf("container %s %s.%s", cname, rk, q), false)
					}
				}
			}
			for _, pk := range []string{"livenessProbe", "readinessProbe", "startupProbe"} {
				if c.has("f:" + pk) {
					add(e, "container "+cname+" "+pk, dc[pk] != nil)
				}
			}
		}
	}
}

// AppliersSeen: whether any write to the namespace's workloads / Services came from a configured applier; false with
// writes present means the appliers are probably misconfigured (every write would look out of band).
func (s *Snapshot) AppliersSeen() (seen, any bool) {
	appliers := s.Appliers
	if appliers == nil {
		appliers = DefaultAppliers
	}
	var metas []meta
	for _, w := range s.Workloads {
		metas = append(metas, w.Metadata)
	}
	for _, sv := range s.Services {
		metas = append(metas, sv.Metadata)
	}
	for _, m := range metas {
		for _, e := range m.ManagedFields {
			if e.Manager == "" {
				continue
			}
			any = true
			for _, a := range appliers {
				if e.Manager == a {
					return true, true
				}
			}
		}
	}
	return false, any
}
