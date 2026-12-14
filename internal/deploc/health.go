package deploc

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/context/upstream"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

// Getter: read-only access to one namespace's objects (kubestate.Kubectl: `kubectl get <kinds> -o json`).
type Getter interface {
	Get(ctx context.Context, namespace string, kinds ...string) ([]byte, error)
}

// Vectorer: instant vector queries with labels (prometheus.Source).
type Vectorer interface {
	Vector(ctx context.Context, expr string, at time.Time) ([]prometheus.Sample, error)
}

// LiveKinds: the kinds one health read gets (one `kubectl get`, read-only).
var LiveKinds = []string{"deployments", "statefulsets", "daemonsets", "pods", "services", "endpoints"}

// Signals.
const (
	SigMissing       = "missing"        // declared in the repository, not in the cluster
	SigScaledToZero  = "scaled_to_zero" // desired replicas 0
	SigNotReady      = "not_ready"      // ready < desired
	SigUnschedulable = "unschedulable"  // a pod the scheduler cannot place
	SigPending       = "pending"        // a pod Pending for another reason
	SigCrashLoop     = "crashloop"      // a container in CrashLoopBackOff / Error
	SigImagePull     = "image_pull"     // a container whose image cannot be pulled
	SigConfigError   = "config_error"   // CreateContainerConfigError / CreateContainerError
	SigRestarts      = "restarts"       // a container restarted shortly before the symptom or since
	SigNoEndpoints   = "no_endpoints"   // a Service the graph reaches it through has no ready address
	SigProbeFailures = "probe_failures" // the kubelet's probes of its pods fail (Prometheus)
	SigAlert         = "alert"          // an alert fires for it (Prometheus ALERTS)
)

type obj struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Name              string            `json:"name"`
		Labels            map[string]string `json:"labels"`
		DeletionTimestamp *time.Time        `json:"deletionTimestamp"`
	} `json:"metadata"`
	Spec struct {
		Replicas *int `json:"replicas"`
		Selector struct {
			MatchLabels map[string]string `json:"matchLabels"`
		} `json:"selector"`
		Type string `json:"type"` // Service
	} `json:"spec"`
	Status struct {
		ReadyReplicas          int    `json:"readyReplicas"`
		NumberReady            int    `json:"numberReady"`
		DesiredNumberScheduled int    `json:"desiredNumberScheduled"`
		Phase                  string `json:"phase"`
		Conditions             []struct {
			Type, Status, Reason string
		} `json:"conditions"`
		ContainerStatuses     []containerStatus `json:"containerStatuses"`
		InitContainerStatuses []containerStatus `json:"initContainerStatuses"`
	} `json:"status"`
	Subsets []struct {
		Addresses []json.RawMessage `json:"addresses"`
	} `json:"subsets"`
}

type containerStatus struct {
	State struct {
		Waiting *struct {
			Reason string `json:"reason"`
		} `json:"waiting"`
	} `json:"state"`
	LastState struct {
		Terminated *struct {
			FinishedAt time.Time `json:"finishedAt"`
		} `json:"terminated"`
	} `json:"lastState"`
}

// live: the namespace's objects, by kind and name.
type live struct {
	workloads map[string]obj // Deployment / StatefulSet / DaemonSet
	services  map[string]obj
	endpoints map[string]obj
	pods      []obj
}

func parseLive(b []byte) (live, error) {
	var list struct {
		Items []obj `json:"items"`
	}
	if err := json.Unmarshal(b, &list); err != nil {
		return live{}, fmt.Errorf("deploc: live objects: %w", err)
	}
	l := live{workloads: map[string]obj{}, services: map[string]obj{}, endpoints: map[string]obj{}}
	for _, o := range list.Items {
		switch o.Kind {
		case "Deployment", "StatefulSet", "DaemonSet":
			l.workloads[o.Metadata.Name] = o
		case "Service":
			l.services[o.Metadata.Name] = o
		case "Endpoints":
			l.endpoints[o.Metadata.Name] = o
		case "Pod":
			if o.Metadata.DeletionTimestamp == nil && o.Status.Phase != "Succeeded" && o.Status.Phase != "Failed" {
				l.pods = append(l.pods, o)
			}
		}
	}
	return l, nil
}

// owner: the live workload whose selector a pod's labels match ("" = none; the first by name).
func (l live) owner(pod obj) string {
	names := make([]string, 0, len(l.workloads))
	for n := range l.workloads {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		sel := l.workloads[n].Spec.Selector.MatchLabels
		if len(sel) == 0 {
			continue
		}
		ok := true
		for k, v := range sel {
			if pod.Metadata.Labels[k] != v {
				ok = false
				break
			}
		}
		if ok {
			return n
		}
	}
	return ""
}

// healthOf: the health of every node of the graph from the live objects (restarts count from since on), plus the
// signals Prometheus gave (extra: node → signals).
func healthOf(g upstream.Graph, l live, since time.Time, extra map[string][]string) map[string]Health {
	podSigs := map[string]map[string]bool{}
	for _, p := range l.pods {
		w := l.owner(p)
		if w == "" {
			continue
		}
		if podSigs[w] == nil {
			podSigs[w] = map[string]bool{}
		}
		for _, s := range podSignals(p, since) {
			podSigs[w][s] = true
		}
	}
	out := map[string]Health{}
	for _, n := range g.Nodes {
		sigs := map[string]bool{}
		known := true
		if n.External() {
			known = false
			if svc, ok := l.services[n.Name]; ok && svc.Spec.Type != "ExternalName" {
				if ep, ok := l.endpoints[n.Name]; ok {
					known = true
					if readyAddresses(ep) == 0 {
						sigs[SigNoEndpoints] = true
					}
				}
			}
		} else {
			w, ok := l.workloads[n.Name]
			switch {
			case !ok:
				sigs[SigMissing] = true
			default:
				desired, ready := replicas(w)
				switch {
				case desired == 0:
					sigs[SigScaledToZero] = true
				case ready < desired:
					sigs[SigNotReady] = true
				}
				for s := range podSigs[n.Name] {
					sigs[s] = true
				}
				for _, sv := range n.Services {
					if ep, ok := l.endpoints[sv]; ok && readyAddresses(ep) == 0 && desired > 0 {
						sigs[SigNoEndpoints] = true
					}
				}
			}
		}
		for _, s := range extra[n.Name] {
			sigs[s] = true
		}
		h := Health{Known: known}
		for s := range sigs {
			h.Signals = append(h.Signals, s)
		}
		sort.Strings(h.Signals)
		out[n.Name] = h
	}
	return out
}

func replicas(w obj) (desired, ready int) {
	if w.Kind == "DaemonSet" {
		return w.Status.DesiredNumberScheduled, w.Status.NumberReady
	}
	desired = 1
	if w.Spec.Replicas != nil {
		desired = *w.Spec.Replicas
	}
	return desired, w.Status.ReadyReplicas
}

func readyAddresses(ep obj) int {
	n := 0
	for _, s := range ep.Subsets {
		n += len(s.Addresses)
	}
	return n
}

// podSignals: what one pod shows.
func podSignals(p obj, since time.Time) []string {
	var out []string
	if p.Status.Phase == "Pending" {
		unsched := false
		for _, c := range p.Status.Conditions {
			if c.Type == "PodScheduled" && c.Status == "False" {
				unsched = true
			}
		}
		if unsched {
			out = append(out, SigUnschedulable)
		} else if len(p.Status.ContainerStatuses) == 0 && len(p.Status.InitContainerStatuses) == 0 {
			out = append(out, SigPending)
		}
	}
	for _, cs := range append(append([]containerStatus(nil), p.Status.InitContainerStatuses...), p.Status.ContainerStatuses...) {
		if w := cs.State.Waiting; w != nil {
			switch w.Reason {
			case "CrashLoopBackOff", "Error":
				out = append(out, SigCrashLoop)
			case "ImagePullBackOff", "ErrImagePull", "InvalidImageName", "ErrImageNeverPull":
				out = append(out, SigImagePull)
			case "CreateContainerConfigError", "CreateContainerError":
				out = append(out, SigConfigError)
			}
		}
		if t := cs.LastState.Terminated; t != nil && !t.FinishedAt.Before(since) {
			out = append(out, SigRestarts)
		}
	}
	return out
}

// promSignals: probe failures and firing alerts of the namespace, by node (a pod's are its owner's). Two instant
// queries at at; an error leaves the signals out (the document says so).
func promSignals(ctx context.Context, v Vectorer, ns string, at time.Time, g upstream.Graph, l live) (map[string][]string, error) {
	out := map[string][]string{}
	nodes := map[string]bool{}
	for _, n := range g.Nodes {
		nodes[n.Name] = true
	}
	podOwner := map[string]string{}
	for _, p := range l.pods {
		podOwner[p.Metadata.Name] = l.owner(p)
	}
	add := func(node, sig string) {
		if !nodes[node] {
			return
		}
		for _, s := range out[node] {
			if s == sig {
				return
			}
		}
		out[node] = append(out[node], sig)
	}
	probes, err := v.Vector(ctx, fmt.Sprintf(`sum by (pod) (increase(prober_probe_total{namespace=%q,result="failed"}[5m]))`, ns), at)
	if err != nil {
		return nil, err
	}
	for _, s := range probes {
		if s.Value > 0 {
			add(podOwner[s.Labels["pod"]], SigProbeFailures)
		}
	}
	alerts, err := v.Vector(ctx, fmt.Sprintf(`ALERTS{alertstate="firing",namespace=%q}`, ns), at)
	if err != nil {
		return nil, err
	}
	for _, s := range alerts {
		if n := alertNode(s.Labels, podOwner, nodes); n != "" {
			add(n, SigAlert)
		}
	}
	return out, nil
}

// alertNode: the node an alert is about: the object labels kube-state-metrics alerts carry first (deployment,
// statefulset, daemonset), then the pod's owner, then a workload / app / service label naming a node.
func alertNode(labels map[string]string, podOwner map[string]string, nodes map[string]bool) string {
	for _, k := range []string{"deployment", "statefulset", "daemonset"} {
		if v := labels[k]; v != "" {
			return v
		}
	}
	if p := labels["pod"]; p != "" {
		if o := podOwner[p]; o != "" {
			return o
		}
	}
	for _, k := range []string{"workload", "app", "service"} {
		if v := labels[k]; nodes[v] {
			return v
		}
	}
	return ""
}

func joinOr(xs []string, sep, none string) string {
	if len(xs) == 0 {
		return none
	}
	return strings.Join(xs, sep)
}
