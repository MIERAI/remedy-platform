package peerdiff

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// class: what kind of difference a feature is. Template and config differences are something someone changed; a
// runtime difference (the image digest behind a tag) is something that changed underneath; placement (the node) is
// expected among replicas and counts only when nothing else differs; the carrier (template revision) is explained by
// the template fields that differ, and is a suspect of its own only when none does.
type class int

const (
	classTemplate class = iota
	classConfig
	classRuntime
	classPlacement
	classCarrier
)

// feature: one comparable fact of a pod. Value is opaque (hashes for anything that can hold a secret).
type feature struct {
	Value string
	Shown string // what the document may print ("" = never printed)
}

// podView: one pod with its features and health.
type podView struct {
	Name, Namespace, Node string
	Bad                   bool
	Why                   string // bad: crashloop | not_ready | pending | restarted | waiting reason class
	Features              map[string]feature
	Events                map[string]int
}

var (
	reasonRe  = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]{0,40}$`)
	shownSafe = regexp.MustCompile(`[^A-Za-z0-9._:/=,;+@ -]`)
)

// defaultTolerations: the ones the API server adds to every pod (never a difference).
func defaultToleration(t map[string]any) bool {
	k, _ := t["key"].(string)
	return k == "node.kubernetes.io/not-ready" || k == "node.kubernetes.io/unreachable"
}

func show(s string, n int) string {
	s = shownSafe.ReplaceAllString(s, "?")
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// normImage: docker.io/library/ and docker.io/ are the default registry.
func normImage(s string) string {
	s = strings.TrimPrefix(s, "docker.io/library/")
	s = strings.TrimPrefix(s, "docker.io/")
	if !strings.Contains(s, ":") && !strings.Contains(s, "@") {
		s += ":latest"
	}
	return s
}

// specFeatures: the template features of a pod spec (the same for a live pod and a declared template).
func specFeatures(ps podSpec) map[string]feature {
	f := map[string]feature{}
	for _, c := range ps.Containers {
		img := normImage(c.Image)
		f["image/"+c.Name] = feature{img, show(img, 80)}
		f["command/"+c.Name] = feature{hashOf(strings.Join(c.Command, "\x00") + "\x01" + strings.Join(c.Args, "\x00")), ""}
		for _, e := range c.Env {
			f["env/"+c.Name+"/"+e.Name] = feature{envDescriptor(e), ""}
		}
		for _, ef := range c.EnvFrom {
			if ef.ConfigMapRef != nil {
				f["envfrom/"+c.Name+"/ConfigMap/"+ef.ConfigMapRef.Name] = feature{"present", "present"}
			}
			if ef.SecretRef != nil {
				f["envfrom/"+c.Name+"/Secret/"+ef.SecretRef.Name] = feature{"present", "present"}
			}
		}
		if len(c.Resources) > 0 {
			b, _ := json.Marshal(c.Resources) // map keys are sorted
			f["resources/"+c.Name] = feature{string(b), show(string(b), 120)}
		}
		probes := map[string]json.RawMessage{"liveness": c.LivenessProbe, "readiness": c.ReadinessProbe, "startup": c.StartupProbe}
		var pb []string
		for _, k := range []string{"liveness", "readiness", "startup"} {
			if len(probes[k]) > 0 && string(probes[k]) != "null" {
				pb = append(pb, k+"="+canonJSON(probes[k]))
			}
		}
		if len(pb) > 0 {
			s := strings.Join(pb, "; ")
			f["probe/"+c.Name] = feature{s, show(s, 120)}
		}
		if len(c.VolumeMounts) > 0 {
			var ms []string
			for _, m := range c.VolumeMounts {
				ms = append(ms, canonJSON(m))
			}
			sort.Strings(ms)
			s := strings.Join(ms, "; ")
			f["mounts/"+c.Name] = feature{s, show(s, 120)}
		}
	}
	for _, v := range ps.Volumes {
		d := volumeDescriptor(v)
		f["volume/"+v.Name] = feature{d, show(d, 80)}
	}
	var tol []string
	for _, t := range ps.Tolerations {
		if defaultToleration(t) {
			continue
		}
		b, _ := json.Marshal(t)
		tol = append(tol, string(b))
	}
	sort.Strings(tol)
	ns, _ := json.Marshal(ps.NodeSelector)
	sched := "nodeSelector=" + string(ns) + " affinity=" + canonJSON(ps.Affinity) + " tolerations=" + strings.Join(tol, ",")
	f["scheduling"] = feature{sched, show(sched, 160)}
	sa := ps.ServiceAccountName
	if sa == "" {
		sa = "default"
	}
	f["serviceaccount"] = feature{sa, show(sa, 60)}
	return f
}

func canonJSON(r json.RawMessage) string {
	if len(r) == 0 || string(r) == "null" {
		return "{}"
	}
	var v any
	if json.Unmarshal(r, &v) != nil {
		return hashOf(string(r))
	}
	b, _ := json.Marshal(v) // map keys sorted
	return string(b)
}

// envDescriptor: a literal value only as its hash; a reference by what it names.
func envDescriptor(e envVar) string {
	switch {
	case e.ValueFrom != nil && e.ValueFrom.ConfigMapKeyRef != nil:
		return "ref:ConfigMap/" + e.ValueFrom.ConfigMapKeyRef.Name + "/" + e.ValueFrom.ConfigMapKeyRef.Key
	case e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil:
		return "ref:Secret/" + e.ValueFrom.SecretKeyRef.Name + "/" + e.ValueFrom.SecretKeyRef.Key
	case e.ValueFrom != nil && e.ValueFrom.FieldRef != nil:
		return "ref:field/" + e.ValueFrom.FieldRef.FieldPath
	case e.ValueFrom != nil && e.ValueFrom.ResourceFieldRef != nil:
		return "ref:resource/" + e.ValueFrom.ResourceFieldRef.Resource
	case e.Value != nil:
		return "lit:" + hashOf(*e.Value)
	}
	return "lit:" + hashOf("")
}

func volumeDescriptor(v volume) string {
	switch {
	case v.ConfigMap != nil:
		return "configMap:" + v.ConfigMap.Name
	case v.Secret != nil:
		return "secret:" + v.Secret.SecretName
	case v.PersistentVolumeClaim != nil:
		return "pvc:" + v.PersistentVolumeClaim.ClaimName
	case v.HostPath != nil:
		return "hostPath:" + v.HostPath.Path
	case len(v.EmptyDir) > 0:
		return "emptyDir:" + canonJSON(v.EmptyDir)
	case len(v.Projected) > 0:
		return "projected:" + hashOf(canonJSON(v.Projected))
	}
	return "other"
}

// version: what a pod read from a ConfigMap / Secret (key "" = all of it). Env values are resolved when a container
// starts: a pod that started after the object's last write read its current value; one that started before read an
// older one (which one is not known, only that it is older than the write).
func (st *nsState) version(kind, name, key string, started time.Time) string {
	if kind == "Secret" && !st.secretsOK {
		return "unreadable" // the same for every pod of the namespace: never a difference
	}
	o, ok := st.objects[kind+"/"+name]
	if !ok {
		return "missing"
	}
	h := o.whole()
	if key != "" {
		v, ok := o.Keys[key]
		if !ok {
			return "nokey"
		}
		h = v
	}
	if started.Before(o.ChangedAt) {
		return "before:" + o.ChangedAt.UTC().Format(time.RFC3339)
	}
	return "h:" + h
}

// view: a pod's features (template + config + runtime + placement + carrier) and health.
func (st *nsState) view(p pod, now, since time.Time) podView {
	v := podView{Name: p.Metadata.Name, Namespace: st.Namespace, Node: p.Spec.NodeName, Features: specFeatures(p.Spec), Events: st.events[p.Metadata.Name]}
	started := p.configStart()
	for _, c := range p.Spec.Containers {
		for _, e := range c.Env {
			if e.ValueFrom == nil {
				continue
			}
			if r := e.ValueFrom.ConfigMapKeyRef; r != nil {
				v.Features["value/"+c.Name+"/"+e.Name] = feature{st.version("ConfigMap", r.Name, r.Key, started), ""}
			}
			if r := e.ValueFrom.SecretKeyRef; r != nil {
				v.Features["value/"+c.Name+"/"+e.Name] = feature{st.version("Secret", r.Name, r.Key, started), ""}
			}
		}
		for _, ef := range c.EnvFrom {
			if ef.ConfigMapRef != nil {
				v.Features["content/ConfigMap/"+ef.ConfigMapRef.Name] = feature{st.version("ConfigMap", ef.ConfigMapRef.Name, "", started), ""}
			}
			if ef.SecretRef != nil {
				v.Features["content/Secret/"+ef.SecretRef.Name] = feature{st.version("Secret", ef.SecretRef.Name, "", started), ""}
			}
		}
	}
	// mounted ConfigMaps / Secrets are refreshed in place: every pod of a namespace sees the same content, so only
	// their content across namespaces can differ (the current content, whatever the start time)
	for _, vol := range p.Spec.Volumes {
		var k, kind, name string
		switch {
		case vol.ConfigMap != nil:
			kind, name = "ConfigMap", vol.ConfigMap.Name
		case vol.Secret != nil:
			kind, name = "Secret", vol.Secret.SecretName
		default:
			continue
		}
		k = "content/" + kind + "/" + name
		if _, ok := v.Features[k]; !ok { // envFrom of the same object: what the process read at start wins
			v.Features[k] = feature{st.version(kind, name, "", now), ""}
		}
	}
	for _, cs := range p.Status.ContainerStatuses {
		if i := strings.Index(cs.ImageID, "sha256:"); i >= 0 {
			d := cs.ImageID[i:]
			v.Features["digest/"+cs.Name] = feature{d, show(d, 19)}
		}
	}
	if p.Spec.NodeName != "" {
		v.Features["node"] = feature{p.Spec.NodeName, show(p.Spec.NodeName, 63)}
	}
	if r := revision(p); r != "" {
		v.Features["revision"] = feature{r, show(r, 20)}
	}
	v.Bad, v.Why = health(p, now, since)
	return v
}

// health: bad (and why), good, or neither ("" why and not bad: a pod that is starting, terminating, or done).
func health(p pod, now, since time.Time) (bool, string) {
	age := now.Sub(p.Metadata.CreationTimestamp)
	if p.Status.Phase == "Pending" && len(p.Status.ContainerStatuses) == 0 {
		if age > 30*time.Second {
			return true, "pending"
		}
		return false, "starting"
	}
	for _, cs := range p.Status.ContainerStatuses {
		if w := cs.State.Waiting; w != nil {
			switch w.Reason {
			case "CrashLoopBackOff":
				return true, "crashloop"
			case "ContainerCreating", "PodInitializing":
				if age > time.Minute {
					return true, "creating"
				}
				return false, "starting"
			case "":
			default:
				return true, "waiting_" + strings.ToLower(show(w.Reason, 30))
			}
		}
		if t := cs.LastState.Terminated; t != nil && t.FinishedAt.After(since) {
			return true, "restarted"
		}
		if t := cs.State.Terminated; t != nil && t.FinishedAt.After(since) {
			return true, "terminated"
		}
	}
	if p.Status.Phase == "Running" && !p.ready() {
		if age > time.Minute {
			return true, "not_ready"
		}
		return false, "starting"
	}
	if p.Status.Phase == "Running" && p.ready() {
		return false, ""
	}
	return false, "other"
}

func good(v podView) bool { return !v.Bad && v.Why == "" }

// classOf: a feature key's class.
func classOf(key string) class {
	switch {
	case key == "node":
		return classPlacement
	case key == "revision":
		return classCarrier
	case strings.HasPrefix(key, "digest/"):
		return classRuntime
	case strings.HasPrefix(key, "value/"), strings.HasPrefix(key, "content/"):
		return classConfig
	}
	return classTemplate
}

// Suspect: one difference between the unhealthy pods and their healthy peers.
type Suspect struct {
	Key        string
	Class      class
	Separation float64 // 1 = every unhealthy pod differs from every healthy one in this feature
	Bad, Good  []string
	// Shown values (both sides; nil when the feature is never printed)
	BadShown, GoodShown []string
	// Declared: the repository's value: "good" (it is what the healthy pods have, not the unhealthy ones), "bad"
	// (it is what the unhealthy pods have), "other", "" = not known
	Declared string
	Object   string // where the difference lives: Deployment/api, ConfigMap/x, Node/n, "" = nowhere to act
	objKey   string // the ConfigMap / Secret key a value difference reads ("" = the whole object)
}

// separation: the share of unhealthy pods whose value no healthy pod has, times the share of healthy pods whose value
// no unhealthy pod has (BubbleUp-style contrast of a selection with its baseline; 1 = a clean split).
func separation(key string, bad, goodPods []podView) (float64, []string, []string, []string, []string, bool) {
	vals := func(ps []podView) (map[string]bool, []string, []string, int) {
		m := map[string]bool{}
		var vs, shown []string
		n := 0
		for _, p := range ps {
			f, ok := p.Features[key]
			if !ok {
				if classOf(key) == classRuntime || key == "node" || key == "revision" {
					continue // a status fact not known for this pod: not a value
				}
				f = feature{"absent", "absent"}
			}
			n++
			if !m[f.Value] {
				m[f.Value] = true
				vs = append(vs, f.Value)
				shown = append(shown, f.Shown)
			}
		}
		return m, vs, shown, n
	}
	bm, bv, bs, nb := vals(bad)
	gm, gv, gs, ng := vals(goodPods)
	if nb == 0 || ng == 0 {
		return 0, nil, nil, nil, nil, false
	}
	cnt := func(ps []podView, other map[string]bool) float64 {
		k, n := 0, 0
		for _, p := range ps {
			f, ok := p.Features[key]
			if !ok {
				if classOf(key) == classRuntime || key == "node" || key == "revision" {
					continue
				}
				f = feature{"absent", "absent"}
			}
			n++
			if !other[f.Value] {
				k++
			}
		}
		return float64(k) / float64(n)
	}
	return cnt(bad, gm) * cnt(goodPods, bm), bv, gv, bs, gs, true
}

// Analysis: the result of comparing the target's unhealthy pods with their healthy peers.
type Analysis struct {
	Workload     string // Deployment/api
	BadPods      []podView
	GoodPods     []podView
	PeersFrom    string    // namespace | siblings
	Suspects     []Suspect // separation ≥ 0.5, ranked
	Decisive     *Suspect
	DecisiveWhy  string // why there is no decisive difference: none | many | node_uncorroborated | ""
	NodeEvidence []string
}

// MaxObjectFields: a decisive difference is one object with at most this many separating fields (several fields of
// the same object changed by one edit); more, or more than one object, is "many": evidence only.
const MaxObjectFields = 3

// analyze ranks the differences and picks the decisive one, if any.
func analyze(workload string, bad, goodPods []podView, declared map[string]feature, declaredObjects map[string]object) Analysis {
	a := Analysis{Workload: workload, BadPods: bad, GoodPods: goodPods}
	keys := map[string]bool{}
	for _, p := range append(append([]podView(nil), bad...), goodPods...) {
		for k := range p.Features {
			keys[k] = true
		}
	}
	var all []Suspect
	for k := range keys {
		s, bv, gv, bs, gs, ok := separation(k, bad, goodPods)
		if !ok || s < 0.5 {
			continue
		}
		sp := Suspect{Key: k, Class: classOf(k), Separation: s, Bad: bv, Good: gv}
		if bs[0] != "" {
			sp.BadShown, sp.GoodShown = bs, gs
		}
		sp.Object, sp.objKey = objectOf(k, workload, bad)
		sp.Declared = declaredSide(sp, declared, declaredObjects)
		all = append(all, sp)
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].Separation != all[j].Separation {
			return all[i].Separation > all[j].Separation
		}
		if rank(all[i].Class) != rank(all[j].Class) {
			return rank(all[i].Class) < rank(all[j].Class)
		}
		return all[i].Key < all[j].Key
	})
	// the template revision is explained by a template field that differs
	templateDiff := false
	for _, s := range all {
		if s.Class == classTemplate && s.Separation == 1 {
			templateDiff = true
		}
	}
	for _, s := range all {
		if s.Class == classCarrier && templateDiff {
			continue
		}
		a.Suspects = append(a.Suspects, s)
	}
	// decisive: the clean splits that are something someone changed, grouped by the object they live in
	byObj := map[string][]Suspect{}
	var objs []string
	var node *Suspect
	for i, s := range a.Suspects {
		if s.Separation < 1 {
			continue
		}
		if s.Class == classPlacement {
			node = &a.Suspects[i]
			continue
		}
		if _, ok := byObj[s.Object]; !ok {
			objs = append(objs, s.Object)
		}
		byObj[s.Object] = append(byObj[s.Object], s)
	}
	switch {
	case len(objs) == 1 && len(byObj[objs[0]]) <= MaxObjectFields:
		d := byObj[objs[0]][0]
		decl := ""
		for i, s := range byObj[objs[0]] {
			if i == 0 {
				decl = s.Declared
			} else if s.Declared != decl {
				decl = "" // the fields disagree about the repository: not known
			}
		}
		d.Declared = decl
		a.Decisive = &d
	case len(objs) >= 1:
		a.DecisiveWhy = "many"
	case node != nil:
		d := *node
		a.Decisive = &d // corroborated by the caller (corroborateNode) or dropped
	default:
		a.DecisiveWhy = "none"
	}
	return a
}

func rank(c class) int {
	return map[class]int{classTemplate: 0, classConfig: 1, classRuntime: 2, classCarrier: 3, classPlacement: 4}[c]
}

// objectOf: the object a difference lives in (where a resync would act) and, for a value read from a ConfigMap /
// Secret key, that key.
func objectOf(key, workload string, bad []podView) (string, string) {
	switch {
	case key == "node":
		if len(bad) > 0 && bad[0].Node != "" {
			return "Node/" + bad[0].Node, ""
		}
		return "", ""
	case strings.HasPrefix(key, "digest/"):
		return "", ""
	case strings.HasPrefix(key, "content/"):
		return strings.TrimPrefix(key, "content/"), ""
	case strings.HasPrefix(key, "value/"):
		// the referenced object, from the env descriptor of the unhealthy pods
		parts := strings.SplitN(strings.TrimPrefix(key, "value/"), "/", 2)
		if len(parts) == 2 && len(bad) > 0 {
			if f, ok := bad[0].Features["env/"+parts[0]+"/"+parts[1]]; ok && strings.HasPrefix(f.Value, "ref:") {
				r := strings.SplitN(strings.TrimPrefix(f.Value, "ref:"), "/", 3)
				if len(r) == 3 {
					return r[0] + "/" + r[1], r[2]
				}
			}
		}
		return "", ""
	}
	return workload, ""
}

// declaredSide: which side the repository is on. Template fields: the declared template's value. ConfigMap / Secret
// values: the live object (what the unhealthy pods read, h:…) against the declared one — the same means the
// repository declares what the unhealthy pods read ("bad"), a different one that the live object was changed around
// the repository and the healthy pods read something else ("good").
func declaredSide(s Suspect, declared map[string]feature, declaredObjects map[string]object) string {
	switch s.Class {
	case classTemplate:
		if declared == nil {
			return ""
		}
		dv := "absent"
		if d, ok := declared[s.Key]; ok {
			dv = d.Value
		}
		return sideOf(dv, s.Bad, s.Good)
	case classConfig:
		want, ok := declaredObjects[s.Object]
		if !ok || len(s.Bad) != 1 || !strings.HasPrefix(s.Bad[0], "h:") {
			return ""
		}
		w := want.whole()
		if s.objKey != "" {
			if w, ok = want.Keys[s.objKey]; !ok {
				return "other"
			}
		}
		if s.Bad[0] == "h:"+w {
			return "bad"
		}
		return "good"
	}
	return ""
}

func sideOf(dv string, bad, goodV []string) string {
	in := func(xs []string) bool {
		for _, x := range xs {
			if x == dv {
				return true
			}
		}
		return false
	}
	switch {
	case in(goodV) && !in(bad) && len(goodV) == 1:
		return "good"
	case in(bad):
		return "bad"
	}
	return "other"
}

// label: how the document names a feature key.
func label(key string) string {
	p := strings.Split(key, "/")
	switch p[0] {
	case "image":
		return "image of container " + p[1]
	case "digest":
		return "image digest of container " + p[1]
	case "command":
		return "command / args of container " + p[1]
	case "env":
		return "env " + strings.Join(p[2:], "/") + " of container " + p[1]
	case "envfrom":
		return "envFrom " + strings.Join(p[2:], "/") + " of container " + p[1]
	case "value":
		return "value read for env " + strings.Join(p[2:], "/") + " of container " + p[1]
	case "content":
		return "content of " + strings.Join(p[1:], "/")
	case "resources":
		return "resources of container " + p[1]
	case "probe":
		return "probes of container " + p[1]
	case "mounts":
		return "volume mounts of container " + p[1]
	case "volume":
		return "volume " + strings.Join(p[1:], "/")
	case "revision":
		return "pod template revision (no compared field differs)"
	}
	return key
}

// describe: one suspect as a document line; values only when the feature is printable, else letters.
func (s Suspect) describe() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: ", label(s.Key))
	if s.BadShown != nil {
		fmt.Fprintf(&b, "unhealthy %s, healthy %s", strings.Join(s.BadShown, " | "), strings.Join(s.GoodShown, " | "))
	} else {
		b.WriteString("value differs (not shown")
		if s.Class == classConfig {
			for _, v := range s.Bad {
				if strings.HasPrefix(v, "h:") {
					b.WriteString("; unhealthy pods read the current object")
				}
			}
			for _, v := range s.Good {
				if t, ok := strings.CutPrefix(v, "before:"); ok {
					b.WriteString("; healthy pods started before its last write " + t)
					break
				}
			}
		}
		b.WriteString(")")
	}
	switch s.Declared {
	case "good":
		b.WriteString("; the repository declares the healthy side")
	case "bad":
		b.WriteString("; the repository declares the unhealthy side")
	case "other":
		b.WriteString("; the repository declares neither")
	}
	fmt.Fprintf(&b, " [separation %.2f]", s.Separation)
	return b.String()
}
