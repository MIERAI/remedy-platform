package kubestate

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Drift (design §6.16): the live objects of the namespace compared with the gitops repository's desired state (the
// rendered environment, gitops.RenderAll). A difference is an out-of-band change — kubectl scale / edit / patch / set
// image — that the gitops controller has not (yet) put back. Deterministic: field by field, only fields the desired
// manifest sets (API-server defaults are not drift), quantities compared by value (0.5 = 500m, 1Gi = 1024Mi).
//
//	Deployment / StatefulSet   missing live; spec.replicas (not when an HPA scales it); per container: image,
//	                           resources limits / requests, liveness / readiness httpGet path and port, declared env values,
//	                           args / command; pod template volumes (name and source)
//	Service                    missing live; spec.selector; each port's targetPort
//
// Out-of-band writes (drift_owned.go): fields that matter for behaviour, written by a field manager other than the
// gitops applier — also when the repository does not declare them (a nodeSelector, a toleration, an env var added live).
//
// Recent: the object's last write (managedFields) is after `since` (lookback before the symptom start): the
// out-of-band change came shortly before the symptom. An old drift is reported but is not a cause of this symptom.

// DriftFinding: one object that differs.
type DriftFinding struct {
	Kind, Name string
	Diffs      []string // "replicas 0 (desired 2)"
	ChangedAt  time.Time
	Recent     bool
	Missing    bool // desired, but not in the cluster
	// Undeclared: fields live that the repository does not declare at all ("nodeSelector", "container api env X") —
	// a re-apply does not remove them under server-side apply (resync adds a replacing sync; verification checks).
	Undeclared []string
}

func (d DriftFinding) String() string {
	return d.Kind + "/" + d.Name + ": " + strings.Join(d.Diffs, "; ")
}

// Drift compares the snapshot with the desired objects (rendered manifests of the namespace's environment).
func (s *Snapshot) Drift(desired []map[string]any, since time.Time) []DriftFinding {
	scaled := map[string]bool{} // workloads an HPA scales: replicas are the HPA's
	for _, h := range s.HPAs {
		scaled[h.Spec.ScaleTargetRef.Kind+"/"+h.Spec.ScaleTargetRef.Name] = true
	}
	var out []DriftFinding
	for _, o := range desired {
		kind, _ := o["kind"].(string)
		md, _ := o["metadata"].(map[string]any)
		name, _ := md["name"].(string)
		if name == "" {
			continue
		}
		var f DriftFinding
		switch kind {
		case "Deployment", "StatefulSet":
			f = s.workloadDrift(kind, name, o, scaled[kind+"/"+name])
		case "Service":
			f = s.serviceDrift(name, o)
		default:
			continue
		}
		if !f.Missing {
			s.ownedDrift(kind, name, o, &f, scaled[kind+"/"+name]) // out-of-band writes the value comparison misses (drift_owned.go)
		}
		if f.Missing || len(f.Diffs) > 0 {
			f.Kind, f.Name = kind, name
			f.Recent = f.Missing || f.ChangedAt.After(since)
			out = append(out, f)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Kind+"/"+out[i].Name < out[j].Kind+"/"+out[j].Name })
	return out
}

func (s *Snapshot) workloadDrift(kind, name string, o map[string]any, hpa bool) DriftFinding {
	var live *Workload
	for i := range s.Workloads {
		if s.Workloads[i].Kind == kind && s.Workloads[i].Metadata.Name == name {
			live = &s.Workloads[i]
		}
	}
	if live == nil {
		return DriftFinding{Missing: true, Diffs: []string{"not in the cluster"}}
	}
	f := DriftFinding{ChangedAt: live.Metadata.changedAt()}
	spec, _ := o["spec"].(map[string]any)
	if want, ok := intOf(spec["replicas"]); ok && !hpa && live.Spec.Replicas != nil && *live.Spec.Replicas != want {
		f.Diffs = append(f.Diffs, fmt.Sprintf("replicas %d (desired %d)", *live.Spec.Replicas, want))
	}
	tpl, _ := spec["template"].(map[string]any)
	pspec, _ := tpl["spec"].(map[string]any)
	sd, su := undeclaredScheduling(live.Spec.Template.Spec, pspec)
	f.Diffs, f.Undeclared = append(f.Diffs, sd...), append(f.Undeclared, su...)
	vd, vu := volumeDiffs(pspec["volumes"], live.Spec.Template.Spec.Volumes)
	f.Diffs, f.Undeclared = append(f.Diffs, vd...), append(f.Undeclared, vu...)
	cs, _ := pspec["containers"].([]any)
	for _, c := range cs {
		dc, _ := c.(map[string]any)
		cname, _ := dc["name"].(string)
		var lc *container
		for i := range live.Spec.Template.Spec.Containers {
			if live.Spec.Template.Spec.Containers[i].Name == cname {
				lc = &live.Spec.Template.Spec.Containers[i]
			}
		}
		if lc == nil {
			f.Diffs = append(f.Diffs, fmt.Sprintf("container %s missing", cname))
			continue
		}
		if img, _ := dc["image"].(string); img != "" && normImage(img) != normImage(lc.Image) {
			f.Diffs = append(f.Diffs, fmt.Sprintf("container %s image %s (desired %s)", cname, lc.Image, img))
		}
		f.Diffs = append(f.Diffs, containerValueDiffs(cname, dc, lc)...)
		res, _ := dc["resources"].(map[string]any)
		for _, kind := range []string{"limits", "requests"} {
			want, _ := res[kind].(map[string]any)
			keys := make([]string, 0, len(want))
			for k := range want {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				w := fmt.Sprint(want[k])
				var got string
				if kind == "limits" {
					got = lc.Resources.Limits[k]
				} else {
					got = lc.Resources.Requests[k]
				}
				if !sameQuantity(w, got) {
					f.Diffs = append(f.Diffs, fmt.Sprintf("container %s %s.%s %s (desired %s)", cname, kind, k, noneIfEmpty(got), w))
				}
			}
		}
		for _, p := range []struct {
			key  string
			live *probe
		}{{"livenessProbe", lc.LivenessProbe}, {"readinessProbe", lc.ReadinessProbe}} {
			dp, _ := dc[p.key].(map[string]any)
			hg, _ := dp["httpGet"].(map[string]any)
			if hg == nil {
				continue
			}
			wantPath, wantPort := fmt.Sprint(hg["path"]), fmt.Sprint(hg["port"])
			if p.live == nil || p.live.HTTPGet == nil {
				f.Diffs = append(f.Diffs, fmt.Sprintf("container %s %s.httpGet missing (desired %s:%s)", cname, p.key, wantPath, wantPort))
				continue
			}
			if hg["path"] != nil && p.live.HTTPGet.Path != wantPath {
				f.Diffs = append(f.Diffs, fmt.Sprintf("container %s %s path %s (desired %s)", cname, p.key, p.live.HTTPGet.Path, wantPath))
			}
			if hg["port"] != nil && portString(p.live.HTTPGet.Port) != portString(hg["port"]) {
				f.Diffs = append(f.Diffs, fmt.Sprintf("container %s %s port %s (desired %s)", cname, p.key, portString(p.live.HTTPGet.Port), portString(hg["port"])))
			}
		}
	}
	return f
}

func (s *Snapshot) serviceDrift(name string, o map[string]any) DriftFinding {
	var live *Service
	for i := range s.Services {
		if s.Services[i].Metadata.Name == name {
			live = &s.Services[i]
		}
	}
	if live == nil {
		return DriftFinding{Missing: true, Diffs: []string{"not in the cluster"}}
	}
	f := DriftFinding{ChangedAt: live.Metadata.changedAt()}
	spec, _ := o["spec"].(map[string]any)
	if sel, ok := spec["selector"].(map[string]any); ok {
		want := map[string]string{}
		for k, v := range sel {
			want[k] = fmt.Sprint(v)
		}
		if !sameMap(want, live.Spec.Selector) {
			f.Diffs = append(f.Diffs, fmt.Sprintf("selector %s (desired %s)", mapString(live.Spec.Selector), mapString(want)))
		}
	}
	ports, _ := spec["ports"].([]any)
	for _, p := range ports {
		dp, _ := p.(map[string]any)
		port, _ := intOf(dp["port"])
		want := dp["targetPort"]
		if want == nil {
			want = port // Kubernetes default: targetPort = port
		}
		for _, lp := range live.Spec.Ports {
			if lp.Port == port && portString(lp.TargetPort) != portString(want) {
				f.Diffs = append(f.Diffs, fmt.Sprintf("port %d targetPort %s (desired %s)", port, portString(lp.TargetPort), portString(want)))
			}
		}
	}
	return f
}

func intOf(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		return int(x), x == math.Trunc(x)
	case string:
		n, err := strconv.Atoi(x)
		return n, err == nil
	}
	return 0, false
}

func portString(v any) string {
	if n, ok := intOf(v); ok {
		return strconv.Itoa(n)
	}
	return fmt.Sprint(v)
}

func noneIfEmpty(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}

// normImage: docker.io/library/x:1 = docker.io/x:1 = x:1.
func normImage(s string) string {
	s = strings.TrimPrefix(s, "docker.io/")
	return strings.TrimPrefix(s, "library/")
}

// sameQuantity: two Kubernetes quantities of the same value ("0.5" = "500m", "1Gi" = "1024Mi"); unparseable ones
// compare as text.
func sameQuantity(a, b string) bool {
	x, okA := quantity(a)
	y, okB := quantity(b)
	if !okA || !okB {
		return strings.TrimSpace(a) == strings.TrimSpace(b)
	}
	return math.Abs(x-y) <= 1e-9*math.Max(math.Abs(x), 1)
}

func quantity(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	for _, x := range []struct {
		suf string
		mul float64
	}{{"Ki", 1 << 10}, {"Mi", 1 << 20}, {"Gi", 1 << 30}, {"Ti", 1 << 40}, {"k", 1e3}, {"M", 1e6}, {"G", 1e9}, {"T", 1e12}, {"m", 1e-3}} {
		if n, ok := strings.CutSuffix(s, x.suf); ok {
			f, err := strconv.ParseFloat(n, 64)
			return f * x.mul, err == nil
		}
	}
	f, err := strconv.ParseFloat(s, 64)
	return f, err == nil
}

func sameMap(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func mapString(m map[string]string) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+m[k])
	}
	return "{" + strings.Join(parts, ",") + "}"
}

// defaultedToleration: tolerations the cluster adds by itself (DefaultTolerationSeconds: not-ready / unreachable,
// NoExecute) — never drift.
func defaultedToleration(t toleration) bool {
	return t.Effect == "NoExecute" && (t.Key == "node.kubernetes.io/not-ready" || t.Key == "node.kubernetes.io/unreachable")
}

// undeclaredScheduling: scheduling fields live on the pod template that the repository does not declare at all —
// drift whoever wrote them (a nodeSelector or toleration added out of band decides where pods may run); a declared
// nodeSelector is compared by value.
func undeclaredScheduling(live podSpec, desired map[string]any) (out, fields []string) {
	if len(live.NodeSelector) > 0 && desired["nodeSelector"] == nil {
		out = append(out, fmt.Sprintf("nodeSelector %s (not in the repository)", mapString(live.NodeSelector)))
		fields = append(fields, "nodeSelector")
	}
	if d, ok := desired["nodeSelector"].(map[string]any); ok {
		want := map[string]string{}
		for k, v := range d {
			want[k] = fmt.Sprint(v)
		}
		if !sameMap(want, live.NodeSelector) {
			out = append(out, fmt.Sprintf("nodeSelector %s (desired %s)", mapString(live.NodeSelector), mapString(want)))
		}
	}
	if len(live.Affinity) > 0 && desired["affinity"] == nil {
		keys := make([]string, 0, len(live.Affinity))
		for k := range live.Affinity {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out = append(out, fmt.Sprintf("affinity %s (not in the repository)", strings.Join(keys, "+")))
		fields = append(fields, "affinity")
	}
	if desired["tolerations"] == nil {
		var ts []string
		for _, t := range live.Tolerations {
			if !defaultedToleration(t) {
				ts = append(ts, t.Key+":"+t.Effect)
			}
		}
		if len(ts) > 0 {
			out = append(out, fmt.Sprintf("tolerations %s (not in the repository)", strings.Join(ts, ", ")))
			fields = append(fields, "tolerations")
		}
	}
	return out, fields
}

// containerValueDiffs: the values of a container's declared env and args / command compared with the live container
// (names only in the text: a value may be a secret). A declared variable is compared by its literal value or, for a
// reference, by what it points at (kind, name, key); a variable the repository does not declare is the owned-fields
// check's (managedFields). args / command differ when either side sets them and they are not equal.
func containerValueDiffs(cname string, dc map[string]any, lc *container) []string {
	var out []string
	liveEnv := map[string]envVar{}
	for _, e := range lc.Env {
		liveEnv[e.Name] = e
	}
	envs, _ := dc["env"].([]any)
	for _, e := range envs {
		d, _ := e.(map[string]any)
		n, _ := d["name"].(string)
		if n == "" {
			continue
		}
		l, ok := liveEnv[n]
		differs := !ok
		if ok {
			if from, isRef := d["valueFrom"].(map[string]any); isRef {
				differs = refOf(from) != refOf(l.ValueFrom)
			} else {
				v, _ := d["value"].(string)
				differs = l.Value != v || len(l.ValueFrom) > 0
			}
		}
		if differs {
			out = append(out, fmt.Sprintf("container %s env %s differs from the repository", cname, n))
		}
	}
	for _, k := range []struct {
		key  string
		live []string
	}{{"command", lc.Command}, {"args", lc.Args}} {
		var want []string
		l, _ := dc[k.key].([]any)
		for _, a := range l {
			want = append(want, fmt.Sprint(a))
		}
		if strings.Join(want, "\x00") != strings.Join(k.live, "\x00") {
			out = append(out, fmt.Sprintf("container %s %s differ from the repository", cname, k.key))
		}
	}
	return out
}

// refOf: what an env var reference points at, as one string ("" for a plain value).
func refOf(from map[string]any) string {
	for _, k := range []string{"secretKeyRef", "configMapKeyRef"} {
		if r, ok := from[k].(map[string]any); ok {
			return fmt.Sprintf("%s/%v/%v", k, r["name"], r["key"])
		}
	}
	if r, ok := from["fieldRef"].(map[string]any); ok {
		return fmt.Sprintf("fieldRef/%v", r["fieldPath"])
	}
	if len(from) == 0 {
		return ""
	}
	keys := make([]string, 0, len(from))
	for k := range from {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return strings.Join(keys, "+")
}

// volumeSource: what a volume is, as one string: its kind and what it names (secret, configMap, claim, host path).
func volumeSource(v map[string]any) string {
	for k, x := range v {
		if k == "name" {
			continue
		}
		m, _ := x.(map[string]any)
		for _, ref := range []string{"secretName", "name", "claimName", "path"} {
			if r, ok := m[ref]; ok {
				return fmt.Sprintf("%s:%v", k, r)
			}
		}
		return k
	}
	return ""
}

// volumeDiffs: the pod template's volumes compared by name and source with the live template's (desired is the
// repository's list); a live volume the repository does not declare is also returned as undeclared.
func volumeDiffs(desired any, live []map[string]any) (diffs, undeclared []string) {
	want := map[string]string{}
	dl, _ := desired.([]any)
	for _, v := range dl {
		m, _ := v.(map[string]any)
		if n, _ := m["name"].(string); n != "" {
			want[n] = volumeSource(m)
		}
	}
	have := map[string]string{}
	for _, m := range live {
		if n, _ := m["name"].(string); n != "" {
			have[n] = volumeSource(m)
		}
	}
	names := map[string]bool{}
	for n := range want {
		names[n] = true
	}
	for n := range have {
		names[n] = true
	}
	var sorted []string
	for n := range names {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)
	for _, n := range sorted {
		w, inWant := want[n]
		h, inHave := have[n]
		switch {
		case inWant && !inHave:
			diffs = append(diffs, fmt.Sprintf("volume %s missing (declared in the repository)", n))
		case !inWant && inHave:
			diffs = append(diffs, fmt.Sprintf("volume %s not in the repository", n))
			undeclared = append(undeclared, "volume "+n)
		case w != h:
			diffs = append(diffs, fmt.Sprintf("volume %s differs from the repository", n))
		}
	}
	return diffs, undeclared
}
