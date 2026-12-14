package diffdx

import (
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
)

// strs: the elements of a list (any slice; expressions build []any) as strings.
func strs(list any) []string {
	v := reflect.ValueOf(list)
	if v.Kind() != reflect.Slice && v.Kind() != reflect.Array {
		return nil
	}
	out := make([]string, 0, v.Len())
	for i := 0; i < v.Len(); i++ {
		e := v.Index(i).Interface()
		if s, ok := e.(string); ok {
			out = append(out, s)
		} else if e != nil {
			out = append(out, fmt.Sprint(e))
		}
	}
	return out
}

// Facts: what the platform observed about one incident, normalized for the trees. Adapters fill it (the kubectl text
// reader for recorded / live kubectl output, FromSymptom for the live context labels); a fact an adapter did not read
// stays empty, and an empty fact never rules a candidate in. Every field is generic Kubernetes / service observation:
// nothing here names an environment.
type Facts struct {
	Namespace string
	// Signals: signal kinds of the error texts (SigConnErrors: some error text is a connection failure, ConnError).
	Signals []string

	Events     []Event     // Warning events of the objects that are unhealthy now
	Pods       []Pod       // pods that are not running and ready, or restarted
	Workloads  []Workload  // workloads of the namespace
	Nodes      []Node      // nodes
	Components []Component // node / control-plane component states that were read
	Quotas     []Quota     // ResourceQuota lines (one per resource)
	Services   []Service   // Services (live and declared)
	Claims     []Claim     // PersistentVolumeClaims that are not bound
	Volumes    []Volume    // PersistentVolumes
	Classes    []string    // storage class names that exist
	// Accounts: the ServiceAccounts of the namespace (nil = not read).
	Accounts []string
	// Sched: the scheduler's reasons for the pending pods (FailedScheduling), one per fragment "N node(s) <reason>".
	Sched []SchedReason
	// Refusals: pod creations refused (FailedCreate of a controller), parsed.
	Refusals []Refusal
	Texts    []Text    // error texts: error-log samples, request errors of alerts
	Anomaly  []Anomaly // metric anomalies (alert evidence heads)
	// Addresses: host:port values of the workloads' declared environments that point inside the namespace.
	Addresses []Address
	// Labels: the live symptom's labels (context providers' facts); nil off the live path.
	Labels map[string]string
}

// Event: one Warning event. Workload: the workload the object belongs to ("" = none / not known).
type Event struct {
	Kind, Name, Workload string
	Reason, Message      string
}

// Pod: an unhealthy pod and what its describe output says.
type Pod struct {
	Name, Workload string
	Status         string // the STATUS column
	Ready          bool
	Restarts       int
	Node           string
	NodeSelector   map[string]string
	// LastReason / ExitCode: the last terminated state of a container (OOMKilled / Error / ...; 0 = none).
	LastReason string
	ExitCode   int
	Ports      []Port
	Liveness   *Probe
	Readiness  *Probe
	Env        map[string]string
	// Mounts: the volumes the first container mounts (by volume name; the projected service-account token excluded).
	Mounts []string
	// ProbeFailures: probe failure event messages, by "liveness" / "readiness".
	LivenessFailed, ReadinessFailed bool
}

// Port: a container port.
type Port struct {
	Number   int
	Protocol string // TCP / UDP / SCTP
}

// Probe: a probe as describe prints it ("http-get http://:8080/healthz delay=5s timeout=1s period=10s #success=1 #failure=3").
type Probe struct {
	Type                                     string // http-get | grpc | tcp-socket | exec
	Port                                     int    // 0 = none / named and unresolved
	Path                                     string
	Delay, Timeout, Period, Success, Failure int
}

// SameTarget: two probes check the same thing the same way (type, port, path).
func (p *Probe) SameTarget(o *Probe) bool {
	return p != nil && o != nil && p.Type == o.Type && p.Port == o.Port && p.Path == o.Path
}

// SameTiming: two probes have the same delay, timeout, period and thresholds.
func (p *Probe) SameTiming(o *Probe) bool {
	return p != nil && o != nil && p.Delay == o.Delay && p.Timeout == o.Timeout && p.Period == o.Period && p.Failure == o.Failure
}

// Workload: a Deployment / StatefulSet / DaemonSet.
type Workload struct {
	Kind, Name     string
	Ready, Desired int
}

// Node: a node; Unschedulable = cordoned (SchedulingDisabled).
type Node struct {
	Name          string
	Ready         bool
	Unschedulable bool
	ControlPlane  bool
	Labels        map[string]string
	Taints        []string // key=value:effect
}

// Component: the state of one component on one node.
type Component struct {
	Node, Name string
	Running    bool
	State      string // the status line as read (e.g. "inactive (dead)")
}

// Quota: one resource of a ResourceQuota.
type Quota struct {
	Name, Resource, Used, Hard string
	Full                       bool // used == hard
}

// Service: a Service. Exists = live; Declared = the workload's manifest declares it.
type Service struct {
	Name             string
	Exists, Declared bool
	Selector         map[string]string
	Ports            []ServicePort
	// Endpoints: ready endpoint addresses ("ip:port"); NoEndpoints = the Service selects no ready pod.
	Endpoints   []string
	NoEndpoints bool
	// SelectsPods: the selector matches the labels of at least one pod of the namespace (false = matches none).
	SelectsPods bool
	// PodPorts: the container ports of a pod the selector matches (nil = not read).
	PodPorts []Port
}

// Address: a host:port value in a workload's declared environment that names a host of the namespace.
type Address struct {
	Workload, Var, Value string
	Host                 string
	Port                 int
	// Service: the host is a Service of the namespace; PortOK: the port is one of its ports.
	Service, PortOK bool
	// Near: the host is not a Service but differs from one only by a suffix / a small edit (a typo, "-invalid").
	Near string
}

// Mentions: an error text names the address (host:port, or a failed lookup of the host).
func (f Facts) Mentions(a Address) bool {
	hp := a.Host + ":" + strconv.Itoa(a.Port)
	for _, t := range f.Texts {
		if strings.Contains(t.Text, hp) || strings.Contains(t.Text, "lookup "+a.Host+" ") || strings.Contains(t.Text, "lookup "+a.Host+":") {
			return true
		}
	}
	return false
}

// ServicePort: one port of a Service.
type ServicePort struct {
	Name       string
	Port       int
	TargetPort string // number or name
	Protocol   string
}

// Claim: a PersistentVolumeClaim that is not bound, with its events.
type Claim struct {
	Name, Workload, Status string
	StorageClass           string
	AccessModes            string
	Request                string
	Volume                 string // spec.volumeName ("" = none)
	Declared, Exists       bool
	Events                 []string
	// SingleMisses: for every PersistentVolume that fails the claim's declared spec on exactly one attribute, that
	// attribute (class | access | capacity | selector | bound), distinct. The claim would bind to such a volume but
	// for that one attribute.
	SingleMisses []string
}

// Volume: a PersistentVolume.
type Volume struct {
	Name, Capacity, AccessModes, Status, Claim, StorageClass string
}

// SchedReason: one fragment of a FailedScheduling message.
type SchedReason struct {
	Workload string
	Count    int
	Text     string
	// Class: node_selector | pod_affinity | insufficient_cpu | insufficient_memory | insufficient_other | taint |
	// node_unschedulable | volume | pvc_unbound | pvc_missing | other.
	Class string
	// Background: the fragment is explained by nodes that refuse every workload of this kind in every incident
	// (control-plane taint, a cordoned control-plane node), not by this incident.
	Background bool
	// NodeFault: the fragment is a node fault's consequence (not-ready / unreachable taint).
	NodeFault bool
}

// Refusal: a controller's pod creation refused.
type Refusal struct {
	Workload string
	Quota    string   // the quota named ("" = not a quota refusal)
	Exceeded []string // the resources it names (requests.cpu, limits.memory, pods, ...)
	// Account: the ServiceAccount a "error looking up service account <ns>/<name>" names ("" = none).
	Account string
	Message string
}

// Text: an error text and where it came from.
type Text struct {
	From string // the workload / alert it came from
	Text string
}

// Anomaly: one metric anomaly line. Kind: Service | Node.
type Anomaly struct {
	Kind, Name, Head string
}

// ---- helpers the trees call (methods of the expression environment) ----

// One: the only distinct non-empty value of xs, "" when there is none or more than one. A conclusion names one object
// or none.
func (Facts) One(list any) string {
	v := ""
	for _, x := range strs(list) {
		if x == "" {
			continue
		}
		if v != "" && v != x {
			return ""
		}
		v = x
	}
	return v
}

// Uniq: the distinct non-empty values, sorted.
func (Facts) Uniq(list any) []string {
	set := map[string]bool{}
	for _, x := range strs(list) {
		if x != "" {
			set[x] = true
		}
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Obj: the culprit object "<Kind>/<namespace>/<name>" of a namespaced object; "" when name is "".
func (f Facts) Obj(kind, name string) string {
	if name == "" {
		return ""
	}
	return kind + "/" + f.Namespace + "/" + name
}

// NodeObj: a node as a culprit object ("" when name is "").
func (Facts) NodeObj(name string) string {
	if name == "" {
		return ""
	}
	return "Node/-/" + name
}

// NamespaceObj: the namespace as a culprit object (a namespace-level object such as its quota).
func (f Facts) NamespaceObj() string {
	if f.Namespace == "" {
		return ""
	}
	return "Namespace/-/" + f.Namespace
}

// WorkloadObj: the workload named as a culprit object, with its kind when it is known (Deployment otherwise).
func (f Facts) WorkloadObj(name string) string {
	if name == "" {
		return ""
	}
	for _, w := range f.Workloads {
		if w.Name == name && w.Kind != "" {
			return f.Obj(w.Kind, name)
		}
	}
	return f.Obj("Deployment", name)
}

// NodesMatching: the nodes that carry every label of sel (an empty selector matches every node).
func (f Facts) NodesMatching(sel map[string]string) []string {
	var out []string
	for _, n := range f.Nodes {
		ok := true
		for k, v := range sel {
			if n.Labels[k] != v {
				ok = false
				break
			}
		}
		if ok {
			out = append(out, n.Name)
		}
	}
	return out
}

// NodeLabelsKnown: node labels were read.
func (f Facts) NodeLabelsKnown() bool {
	for _, n := range f.Nodes {
		if len(n.Labels) > 0 {
			return true
		}
	}
	return false
}

// HasPort: a container port of p with the number n.
func (Facts) HasPort(p Pod, n int) bool {
	for _, x := range p.Ports {
		if x.Number == n {
			return true
		}
	}
	return false
}

// SchedClasses: the classes of the scheduler's reasons that are neither background nor node-fault consequences.
func (f Facts) SchedClasses() []string {
	var xs []string
	for _, r := range f.Sched {
		if !r.Background && !r.NodeFault {
			xs = append(xs, r.Class)
		}
	}
	return f.Uniq(xs)
}

// SchedWorkloads: the workloads with scheduler reasons.
func (f Facts) SchedWorkloads() []string {
	var xs []string
	for _, r := range f.Sched {
		xs = append(xs, r.Workload)
	}
	return f.Uniq(xs)
}

// Contains: s contains sub (case-insensitive).
func (Facts) Contains(s, sub string) bool {
	return strings.Contains(strings.ToLower(s), strings.ToLower(sub))
}

// PodSelector: the nodeSelector of the workload's pods (the first unhealthy pod that has one; nil = none).
func (f Facts) PodSelector(workload string) map[string]string {
	for _, p := range f.Pods {
		if p.Workload == workload && len(p.NodeSelector) > 0 {
			return p.NodeSelector
		}
	}
	return nil
}

// SelectedNodes: the nodes the workload's nodeSelector allows (every node when it has none).
func (f Facts) SelectedNodes(workload string) []Node {
	sel := f.PodSelector(workload)
	var out []Node
	for _, n := range f.Nodes {
		if labelsMatch(sel, n.Labels) {
			out = append(out, n)
		}
	}
	return out
}

// Tainted: the node carries a taint that is not one of Kubernetes' own node-condition / cordon taints
// (node.kubernetes.io/*) or the control-plane taint.
func (Facts) Tainted(n Node) bool {
	for _, t := range n.Taints {
		if !strings.HasPrefix(t, "node.kubernetes.io/") && !strings.HasPrefix(t, "node-role.kubernetes.io/") {
			return true
		}
	}
	return false
}

// NodeFault: a node is not Ready or a node component is not running (what follows from it is not a placement rule).
func (f Facts) NodeFault() bool {
	for _, n := range f.Nodes {
		if !n.Ready {
			return true
		}
	}
	for _, c := range f.Components {
		if !c.Running {
			return true
		}
	}
	return false
}

// PortProblem: what is wrong with how a Service maps to its pods' ports: "target" (a numeric target port no selected pod
// serves, or a named target port while the Service has no endpoints although it selects pods), "protocol" (the target
// port is served with another protocol), "" (nothing seen, or the pod ports were not read).
func (Facts) PortProblem(s Service) string {
	if !s.Exists || !s.SelectsPods {
		return ""
	}
	for _, sp := range s.Ports {
		n, err := strconv.Atoi(sp.TargetPort)
		if err != nil {
			if sp.TargetPort != "" && s.NoEndpoints {
				return "target"
			}
			continue
		}
		if len(s.PodPorts) == 0 {
			continue
		}
		served, sameProto := false, false
		for _, p := range s.PodPorts {
			if p.Number == n {
				served = true
				sameProto = sameProto || p.Protocol == sp.Protocol
			}
		}
		switch {
		case !served:
			return "target"
		case !sameProto:
			return "protocol"
		}
	}
	return ""
}
