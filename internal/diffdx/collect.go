package diffdx

import (
	"regexp"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Kubectl: read-only kubectl text of one namespace (recorded or live). Every method returns "" when the object or
// output is not available; unknown is never healthy and never a finding.
type Kubectl interface {
	// Get: the table of a resource kind ("pods", "deployments", ...); wide / labels: the -o wide / --show-labels form.
	Get(kind string, wide, labels bool) string
	// Describe: kubectl describe of one object.
	Describe(kind, name string) string
	// Manifest: the declared manifest of an application (multi-document YAML), "" = none.
	Manifest(app string) string
	// Component: the systemd-style status text of a component on a node ("" = not readable).
	Component(node, component string) string
}

// Limits of one collection (reads of the observed system per incident).
type Limits struct {
	Describes  int      // describe calls in all (0 = 60)
	Manifests  int      // manifest reads (0 = 20)
	Components []string // node components to read on every node (nil = kubelet, containerd, kube-proxy)
	// ControlPlane: components read on control-plane nodes in addition (nil = kube-scheduler).
	ControlPlane []string
}

// Collect reads the namespace through k into Facts (the triage's first look, deeper: describe of what is unhealthy,
// the Services and claims, the nodes, the components). Deterministic for the same outputs.
func Collect(k Kubectl, ns string, lim Limits) Facts {
	if lim.Describes == 0 {
		lim.Describes = 60
	}
	if lim.Manifests == 0 {
		lim.Manifests = 20
	}
	if lim.Components == nil {
		lim.Components = []string{"kubelet", "containerd", "kube-proxy"}
	}
	if lim.ControlPlane == nil {
		lim.ControlPlane = []string{"kube-scheduler"}
	}
	f := Facts{Namespace: ns}
	describes := 0
	describe := func(kind, name string) string {
		if describes >= lim.Describes {
			return ""
		}
		describes++
		return k.Describe(kind, name)
	}
	addEvents := func(kind, name, wl, text string) {
		for _, e := range DescribeEvents(text) {
			if e.Type != "Warning" {
				continue
			}
			f.Events = append(f.Events, Event{Kind: kind, Name: name, Workload: wl, Reason: e.Reason, Message: e.Message})
			switch e.Reason {
			case "FailedScheduling":
				for _, r := range SchedFragments(e.Message) {
					r.Workload = wl
					f.Sched = append(f.Sched, r)
				}
			case "FailedCreate":
				f.Refusals = append(f.Refusals, ParseRefusal(wl, e.Message))
			}
		}
	}

	// workloads
	for _, kind := range []struct{ res, kind string }{{"deployments", "Deployment"}, {"statefulsets", "StatefulSet"}, {"daemonsets", "DaemonSet"}} {
		for _, r := range Table(k.Get(kind.res, false, false)) {
			w := Workload{Kind: kind.kind, Name: r["NAME"]}
			if a, b, ok := Ratio(r["READY"]); ok {
				w.Ready, w.Desired = a, b
			} else {
				w.Desired, _ = strconv.Atoi(r["DESIRED"])
				w.Ready, _ = strconv.Atoi(r["READY"])
			}
			f.Workloads = append(f.Workloads, w)
		}
	}
	// nodes (labels, cordon, taints) and their components
	cordonedWorkers := 0
	for _, r := range Table(k.Get("nodes", false, true)) {
		n := Node{Name: r["NAME"], Labels: ParseLabels(r["LABELS"])}
		for _, p := range strings.Split(r["STATUS"], ",") {
			switch p {
			case "Ready":
				n.Ready = true
			case "SchedulingDisabled":
				n.Unschedulable = true
			}
		}
		n.ControlPlane = strings.Contains(r["ROLES"], "control-plane") || strings.Contains(r["ROLES"], "master")
		if d := describe("nodes", n.Name); d != "" {
			n.Taints = describeList(d, "Taints")
		}
		if n.Unschedulable && !n.ControlPlane {
			cordonedWorkers++
		}
		f.Nodes = append(f.Nodes, n)
		comps := append([]string(nil), lim.Components...)
		if n.ControlPlane {
			comps = append(comps, lim.ControlPlane...)
		}
		for _, c := range comps {
			st := k.Component(n.Name, c)
			if !strings.Contains(st, "Active:") {
				continue
			}
			active := activeLine(st)
			f.Components = append(f.Components, Component{Node: n.Name, Name: c, Running: strings.HasPrefix(active, "active (running)"), State: active})
		}
	}
	// pods that are unhealthy now
	podLabels := map[string]map[string]string{}
	for _, r := range Table(k.Get("pods", false, true)) {
		podLabels[r["NAME"]] = ParseLabels(r["LABELS"])
	}
	for _, r := range Table(k.Get("pods", false, false)) {
		if !PodUnhealthy(r) {
			continue
		}
		p := Pod{Name: r["NAME"], Workload: WorkloadOfPod(r["NAME"]), Status: r["STATUS"], Restarts: Restarts(r["RESTARTS"])}
		if a, b, ok := Ratio(r["READY"]); ok {
			p.Ready = a == b
		}
		d := describe("pods", p.Name)
		DescribePod(&p, d)
		for _, e := range DescribeEvents(d) {
			if e.Type != "Warning" || e.Reason != "Unhealthy" {
				continue
			}
			switch {
			case strings.HasPrefix(e.Message, "Liveness probe"):
				p.LivenessFailed = true
			case strings.HasPrefix(e.Message, "Readiness probe"):
				p.ReadinessFailed = true
			}
		}
		addEvents("Pod", p.Name, p.Workload, d)
		f.Pods = append(f.Pods, p)
	}
	// replica sets short of their pods: their creation events
	short := map[string]bool{}
	for _, w := range f.Workloads {
		if w.Ready < w.Desired {
			short[w.Name] = true
		}
	}
	for _, r := range Table(k.Get("replicasets", false, false)) {
		wl := WorkloadOfReplicaSet(r["NAME"])
		if !short[wl] || r["DESIRED"] == "" || r["DESIRED"] == "0" || r["CURRENT"] == r["DESIRED"] {
			continue
		}
		addEvents("ReplicaSet", r["NAME"], wl, describe("replicasets", r["NAME"]))
	}
	// a cordon that only covers control-plane nodes is background (they refuse application pods in every incident)
	for i := range f.Sched {
		if f.Sched[i].Class == "node_unschedulable" && cordonedWorkers == 0 {
			f.Sched[i].Background = true
		}
	}
	// quotas
	for _, q := range Table(k.Get("resourcequota", false, false)) {
		for _, col := range []string{"REQUEST", "LIMIT"} {
			for _, part := range strings.Split(q[col], ",") {
				key, v, ok := strings.Cut(strings.TrimSpace(part), ":")
				if !ok {
					continue
				}
				used, hard, found := strings.Cut(strings.TrimSpace(v), "/")
				if !found {
					continue
				}
				f.Quotas = append(f.Quotas, Quota{Name: q["NAME"], Resource: strings.TrimSpace(key), Used: used, Hard: hard, Full: used != "" && quantityGE(used, hard)})
			}
		}
	}
	// declared objects of the applications (Services, claims)
	declaredSvc, declaredPVC := map[string]bool{}, map[string]string{}
	claimSpecs := map[string]*claimSpec{}
	envOf := map[string][]envVar{}
	for i, w := range f.Workloads {
		if i >= lim.Manifests {
			break
		}
		for _, d := range manifestObjects(k.Manifest(w.Name)) {
			switch d.Kind {
			case "Service":
				declaredSvc[d.Name] = true
			case "PersistentVolumeClaim":
				declaredPVC[d.Name] = w.Name
				claimSpecs[d.Name] = d.Claim
			case w.Kind:
				if d.Name == w.Name {
					envOf[w.Name] = d.Env
				}
			}
		}
	}
	// Services and their endpoints
	eps := map[string]string{}
	for _, e := range Table(k.Get("endpoints", false, false)) {
		eps[e["NAME"]] = e["ENDPOINTS"]
	}
	live := map[string]bool{}
	for _, r := range Table(k.Get("services", true, false)) {
		s := Service{Name: r["NAME"], Exists: true, Declared: declaredSvc[r["NAME"]], Selector: ParseLabels(r["SELECTOR"])}
		live[s.Name] = true
		if e := eps[s.Name]; e != "" && e != "<none>" {
			s.Endpoints = strings.Split(e, ",")
		} else {
			s.NoEndpoints = true
		}
		for _, pn := range sortedPodNames(podLabels) {
			if len(s.Selector) > 0 && labelsMatch(s.Selector, podLabels[pn]) {
				s.SelectsPods = true
				var p Pod
				DescribePod(&p, describe("pods", pn))
				s.PodPorts = p.Ports
				break
			}
		}
		s.Ports = describeServicePorts(describe("services", s.Name))
		f.Services = append(f.Services, s)
	}
	for name := range declaredSvc {
		if !live[name] {
			f.Services = append(f.Services, Service{Name: name, Declared: true})
		}
	}
	f.Addresses = addresses(f, envOf)
	// volumes, claims not bound, storage classes
	pvLabels := map[string]map[string]string{}
	for _, r := range Table(k.Get("persistentvolumes", false, true)) {
		f.Volumes = append(f.Volumes, Volume{Name: r["NAME"], Capacity: r["CAPACITY"], AccessModes: r["ACCESS MODES"], Status: r["STATUS"], Claim: r["CLAIM"], StorageClass: r["STORAGECLASS"]})
		pvLabels[r["NAME"]] = ParseLabels(r["LABELS"])
	}
	livePVC := map[string]bool{}
	for _, r := range Table(k.Get("persistentvolumeclaims", false, false)) {
		livePVC[r["NAME"]] = true
		if r["STATUS"] == "Bound" {
			continue
		}
		c := Claim{Name: r["NAME"], Status: r["STATUS"], StorageClass: r["STORAGECLASS"], AccessModes: r["ACCESS MODES"], Volume: r["VOLUME"], Exists: true, Workload: declaredPVC[r["NAME"]]}
		d := describe("persistentvolumeclaims", c.Name)
		if c.StorageClass == "" {
			c.StorageClass = strings.TrimSpace(fieldOf(d, "StorageClass"))
		}
		for _, e := range DescribeEvents(d) {
			c.Events = append(c.Events, e.Reason+": "+e.Message)
		}
		if spec := claimSpecs[c.Name]; spec != nil {
			c.SingleMisses = singleMisses(ns, c.Name, spec, f.Volumes, pvLabels)
		}
		f.Claims = append(f.Claims, c)
	}
	for name, wl := range declaredPVC {
		if !livePVC[name] {
			f.Claims = append(f.Claims, Claim{Name: name, Workload: wl, Declared: true})
		}
	}
	for _, r := range Table(k.Get("serviceaccounts", false, false)) {
		f.Accounts = append(f.Accounts, r["NAME"])
	}
	for _, r := range Table(k.Get("storageclasses", false, false)) {
		if fs := strings.Fields(r["NAME"]); len(fs) > 0 {
			f.Classes = append(f.Classes, fs[0])
		}
	}
	return f
}

func activeLine(status string) string {
	for _, l := range strings.Split(status, "\n") {
		if t := strings.TrimSpace(l); strings.HasPrefix(t, "Active:") {
			return strings.TrimSpace(strings.TrimPrefix(t, "Active:"))
		}
	}
	return ""
}

// describeList: a describe field that continues on indented lines ("Taints: a\n           b"); "<none>" = none.
func describeList(d, key string) []string {
	var out []string
	in := false
	for _, l := range strings.Split(d, "\n") {
		if strings.HasPrefix(l, key+":") {
			in = true
			l = strings.TrimPrefix(l, key+":")
		} else if in && (l == "" || l[0] != ' ') {
			break
		}
		if in {
			if v := strings.TrimSpace(l); v != "" && v != "<none>" {
				out = append(out, v)
			}
		}
	}
	return out
}

func fieldOf(d, key string) string {
	for _, l := range strings.Split(d, "\n") {
		if strings.HasPrefix(l, key+":") {
			return strings.TrimPrefix(l, key+":")
		}
	}
	return ""
}

var reSvcPort = regexp.MustCompile(`^(\S+\s+)?(\d+)/(TCP|UDP|SCTP)$`)

// describeServicePorts: "Port: grpc 9555/TCP" + "TargetPort: 9555/TCP" pairs of a Service describe.
func describeServicePorts(d string) []ServicePort {
	var out []ServicePort
	for _, l := range strings.Split(d, "\n") {
		key, val, ok := strings.Cut(l, ":")
		if !ok {
			continue
		}
		val = strings.TrimSpace(val)
		switch strings.TrimSpace(key) {
		case "Port":
			m := reSvcPort.FindStringSubmatch(val)
			if m == nil {
				continue
			}
			n, _ := strconv.Atoi(m[2])
			out = append(out, ServicePort{Name: strings.TrimSpace(m[1]), Port: n, Protocol: m[3]})
		case "TargetPort":
			if len(out) > 0 {
				t, _, _ := strings.Cut(val, "/")
				out[len(out)-1].TargetPort = t
			}
		}
	}
	return out
}

type objRef struct {
	Kind, Name string
	Claim      *claimSpec
	Env        []envVar // the containers' env of a workload
}

type envVar struct{ Name, Value string }

type claimSpec struct {
	AccessModes []string
	Storage     string
	Class       *string
	Selector    map[string]string
	VolumeName  string
}

func manifestObjects(m string) []objRef {
	var out []objRef
	dec := yaml.NewDecoder(strings.NewReader(m))
	for {
		var d struct {
			Kind     string `yaml:"kind"`
			Metadata struct {
				Name string `yaml:"name"`
			} `yaml:"metadata"`
			Spec struct {
				AccessModes []string `yaml:"accessModes"`
				Resources   struct {
					Requests map[string]string `yaml:"requests"`
				} `yaml:"resources"`
				StorageClassName *string `yaml:"storageClassName"`
				Selector         struct {
					MatchLabels map[string]string `yaml:"matchLabels"`
				} `yaml:"selector"`
				VolumeName string `yaml:"volumeName"`
				Template   struct {
					Spec struct {
						Containers []struct {
							Env []struct {
								Name  string `yaml:"name"`
								Value string `yaml:"value"`
							} `yaml:"env"`
						} `yaml:"containers"`
					} `yaml:"spec"`
				} `yaml:"template"`
			} `yaml:"spec"`
		}
		if err := dec.Decode(&d); err != nil {
			break
		}
		if d.Kind != "" && d.Metadata.Name != "" {
			o := objRef{Kind: d.Kind, Name: d.Metadata.Name}
			if d.Kind == "PersistentVolumeClaim" {
				o.Claim = &claimSpec{AccessModes: d.Spec.AccessModes, Storage: d.Spec.Resources.Requests["storage"], Class: d.Spec.StorageClassName,
					Selector: d.Spec.Selector.MatchLabels, VolumeName: d.Spec.VolumeName}
			}
			for _, c := range d.Spec.Template.Spec.Containers {
				for _, e := range c.Env {
					o.Env = append(o.Env, envVar{e.Name, e.Value})
				}
			}
			out = append(out, o)
		}
	}
	return out
}

func labelsMatch(sel, labels map[string]string) bool {
	for k, v := range sel {
		if labels[k] != v {
			return false
		}
	}
	return true
}

// quantityGE: used ≥ hard for Kubernetes quantities ("1500m" vs "2", "1Gi" vs "1024Mi"); plain string equality when
// either does not parse.
func quantityGE(used, hard string) bool {
	u, ok1 := quantity(used)
	h, ok2 := quantity(hard)
	if !ok1 || !ok2 {
		return used == hard
	}
	return u >= h
}

func quantity(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	mult := 1.0
	for _, sfx := range []struct {
		s string
		m float64
	}{{"Ki", 1 << 10}, {"Mi", 1 << 20}, {"Gi", 1 << 30}, {"Ti", 1 << 40}, {"m", 0.001}, {"k", 1e3}, {"M", 1e6}, {"G", 1e9}, {"T", 1e12}} {
		if strings.HasSuffix(s, sfx.s) {
			s, mult = strings.TrimSuffix(s, sfx.s), sfx.m
			break
		}
	}
	v, err := strconv.ParseFloat(s, 64)
	return v * mult, err == nil
}

var accessShort = map[string]string{"ReadWriteOnce": "RWO", "ReadOnlyMany": "ROX", "ReadWriteMany": "RWX", "ReadWriteOncePod": "RWOP"}

// singleMisses: for each volume, the attributes of the declared claim spec it fails (static binding: class, access
// modes, capacity, selector, already bound to another claim); the distinct attributes of the volumes that fail exactly
// one.
func singleMisses(ns, claim string, spec *claimSpec, vols []Volume, labels map[string]map[string]string) []string {
	set := map[string]bool{}
	for _, v := range vols {
		var miss []string
		cls := ""
		if spec.Class != nil {
			cls = *spec.Class
		}
		if spec.Class != nil && cls != v.StorageClass {
			miss = append(miss, "class")
		}
		have := map[string]bool{}
		for _, m := range strings.Split(v.AccessModes, ",") {
			have[strings.TrimSpace(m)] = true
		}
		for _, m := range spec.AccessModes {
			if !have[accessShort[m]] && !have[m] {
				miss = append(miss, "access")
				break
			}
		}
		if spec.Storage != "" {
			if q, ok := quantity(v.Capacity); ok {
				if r, ok := quantity(spec.Storage); ok && q < r {
					miss = append(miss, "capacity")
				}
			}
		}
		if len(spec.Selector) > 0 && !labelsMatch(spec.Selector, labels[v.Name]) {
			miss = append(miss, "selector")
		}
		if v.Status == "Bound" && v.Claim != ns+"/"+claim {
			miss = append(miss, "bound")
		}
		if spec.VolumeName != "" && spec.VolumeName != v.Name {
			continue // the claim names another volume
		}
		if len(miss) == 1 {
			set[miss[0]] = true
		}
	}
	var out []string
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedPodNames(m map[string]map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

var reHostPort = regexp.MustCompile(`^(?:[a-z]+://)?([a-z0-9]([a-z0-9-]*[a-z0-9])?)(\.[a-z0-9.-]+)?:(\d+)$`)

// addresses: the host:port env values of the workloads that name a namespace-local host (a bare name or
// name.<namespace>[.svc...]), with what the Services say about them.
func addresses(f Facts, envOf map[string][]envVar) []Address {
	svcs := map[string]Service{}
	for _, s := range f.Services {
		if s.Exists {
			svcs[s.Name] = s
		}
	}
	var out []Address
	for _, w := range f.Workloads {
		for _, e := range envOf[w.Name] {
			m := reHostPort.FindStringSubmatch(strings.TrimSpace(e.Value))
			if m == nil {
				continue
			}
			if dom := m[3]; dom != "" && !strings.HasPrefix(dom, "."+f.Namespace) {
				continue // another namespace or an outside host
			}
			a := Address{Workload: w.Name, Var: e.Name, Value: e.Value, Host: m[1]}
			a.Port, _ = strconv.Atoi(m[4])
			if s, ok := svcs[a.Host]; ok {
				a.Service = true
				for _, p := range s.Ports {
					a.PortOK = a.PortOK || p.Port == a.Port
				}
			} else {
				for name := range svcs {
					if near(a.Host, name) && (a.Near == "" || name < a.Near) {
						a.Near = name
					}
				}
			}
			out = append(out, a)
		}
	}
	return out
}

// near: a is b with a suffix or prefix added ("db-invalid" / "db"), or within two edits of b (a typo).
func near(a, b string) bool {
	if a == b {
		return false
	}
	if strings.HasPrefix(a, b+"-") || strings.HasPrefix(b, a+"-") || strings.HasSuffix(a, "-"+b) {
		return true
	}
	return editDistance(a, b) <= 2 && len(b) > 4
}

func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			c := 1
			if a[i-1] == b[j-1] {
				c = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+c)
		}
		prev = cur
	}
	return prev[len(b)]
}
