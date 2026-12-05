package kubestate

import (
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"time"
)

// Template change (design §6.8): what the newest ReplicaSet of a Deployment changed against the one before it, when it
// was created after `since` — the release shortly before the symptom, read from the cluster (works whether or not the
// change went through gitops). Fields compared per container: image, command, args, env, resources, liveness /
// readiness / startup probes; per init container (fields init_*): image, command, args, env; for the pod: the ConfigMap /
// Secret references of its volumes (volumes) and the scheduling constraints nodeSelector (node_selector), affinity,
// tolerations. Container is the main container that changed, else the init container (InitContainer), else "". An object-state fix (restore the probe, roll the configuration back) undoes exactly that
// change; a symptom fix (more memory, a new probe timing) only works around it.
type TemplateChange struct {
	Container string
	Fields    []string // image | command | args | env | resources | probe | init_image | init_command | init_args | init_env | volumes | node_selector | affinity | tolerations
	// InitContainer: Container is an init container (the fields are its init_* ones)
	InitContainer bool
	At            time.Time
}

// TemplateChange of the Deployment called name (nil = no ReplicaSet created after since, or nothing compared changed).
func (s *Snapshot) TemplateChange(name string, since time.Time) *TemplateChange {
	var rss []*ReplicaSet
	for i := range s.ReplicaSets {
		rs := &s.ReplicaSets[i]
		if k, o := rs.Metadata.owner(); k == "Deployment" && o == name {
			rss = append(rss, rs)
		}
	}
	if len(rss) < 2 {
		return nil
	}
	sort.Slice(rss, func(i, j int) bool { return rss[i].Metadata.CreationTimestamp.After(rss[j].Metadata.CreationTimestamp) })
	cur, prev := rss[0], rss[1]
	if !cur.Metadata.CreationTimestamp.After(since) {
		return nil
	}
	var pod []string // scheduling constraints of the pod
	cs, ps := cur.Spec.Template.Spec, prev.Spec.Template.Spec
	if !reflect.DeepEqual(nonEmpty(cs.NodeSelector), nonEmpty(ps.NodeSelector)) {
		pod = append(pod, "node_selector")
	}
	if !reflect.DeepEqual(nonEmpty(cs.Affinity), nonEmpty(ps.Affinity)) {
		pod = append(pod, "affinity")
	}
	if !reflect.DeepEqual(nonEmpty(cs.Tolerations), nonEmpty(ps.Tolerations)) {
		pod = append(pod, "tolerations")
	}
	if !reflect.DeepEqual(volumeRefs(cs.Volumes), volumeRefs(ps.Volumes)) {
		pod = append([]string{"volumes"}, pod...)
	}
	byName := map[string]container{}
	for _, c := range prev.Spec.Template.Spec.Containers {
		byName[c.Name] = c
	}
	for _, c := range cur.Spec.Template.Spec.Containers {
		p, ok := byName[c.Name]
		if !ok {
			continue
		}
		var fields []string
		if c.Image != p.Image {
			fields = append(fields, "image")
		}
		if !reflect.DeepEqual(c.Command, p.Command) {
			fields = append(fields, "command")
		}
		if !reflect.DeepEqual(c.Args, p.Args) {
			fields = append(fields, "args")
		}
		if !reflect.DeepEqual(envMap(c.Env), envMap(p.Env)) {
			fields = append(fields, "env")
		}
		if !reflect.DeepEqual(c.Resources, p.Resources) {
			fields = append(fields, "resources")
		}
		if !reflect.DeepEqual(c.LivenessProbe, p.LivenessProbe) || !reflect.DeepEqual(c.ReadinessProbe, p.ReadinessProbe) ||
			!reflect.DeepEqual(c.StartupProbe, p.StartupProbe) {
			fields = append(fields, "probe")
		}
		if len(fields) > 0 {
			return &TemplateChange{Container: c.Name, Fields: append(fields, pod...), At: cur.Metadata.CreationTimestamp}
		}
	}
	// init containers: what runs before the main containers (a broken one keeps the pod in Init:CrashLoopBackOff)
	prevInit := map[string]container{}
	for _, c := range ps.InitContainers {
		prevInit[c.Name] = c
	}
	for _, c := range cs.InitContainers {
		p, ok := prevInit[c.Name]
		if !ok {
			continue
		}
		var fields []string
		if c.Image != p.Image {
			fields = append(fields, "init_image")
		}
		if !reflect.DeepEqual(c.Command, p.Command) {
			fields = append(fields, "init_command")
		}
		if !reflect.DeepEqual(c.Args, p.Args) {
			fields = append(fields, "init_args")
		}
		if !reflect.DeepEqual(envMap(c.Env), envMap(p.Env)) {
			fields = append(fields, "init_env")
		}
		if len(fields) > 0 {
			return &TemplateChange{Container: c.Name, InitContainer: true, Fields: append(fields, pod...), At: cur.Metadata.CreationTimestamp}
		}
	}
	if len(pod) > 0 {
		return &TemplateChange{Fields: pod, At: cur.Metadata.CreationTimestamp}
	}
	return nil
}

// volumeRefs: volume name → the ConfigMap / Secret it mounts ("" for other kinds).
func volumeRefs(vs []volume) map[string]string {
	m := map[string]string{}
	for _, v := range vs {
		switch {
		case v.ConfigMap != nil:
			m[v.Name] = "configMap:" + v.ConfigMap.Name
		case v.Secret != nil:
			m[v.Name] = "secret:" + v.Secret.SecretName
		default:
			m[v.Name] = ""
		}
	}
	if len(m) == 0 {
		return nil
	}
	return m
}

// nonEmpty: nil for an empty map / slice (an absent and an empty field are the same constraint).
func nonEmpty[T any](v T) any {
	rv := reflect.ValueOf(v)
	if (rv.Kind() == reflect.Map || rv.Kind() == reflect.Slice) && rv.Len() == 0 {
		return nil
	}
	return v
}

// SchedulingRestorable (design §6.8): the release changed a scheduling constraint AND the scheduler's reasons for the
// target's unschedulable pods point at that constraint — node_selector ↔ nodeSelector / affinity, pod_affinity ↔
// affinity, taint ↔ tolerations — and at nothing on the nodes' side (cordoned nodes, insufficient resources, volumes,
// unknown). Returns the changed constraints ("" = not restorable). A taint reason next to a node_selector one is
// common (control-plane taints) and does not block.
func SchedulingRestorable(t *TemplateChange, unsched []PodIssue) string {
	if t == nil || len(unsched) == 0 {
		return ""
	}
	var sched []string
	for _, f := range t.Fields {
		if f == "node_selector" || f == "affinity" || f == "tolerations" {
			sched = append(sched, f)
		}
	}
	if len(sched) == 0 {
		return ""
	}
	points := map[string][]string{"node_selector": {"node_selector", "affinity"}, "pod_affinity": {"affinity"}, "taint": {"tolerations"}}
	matched := false
	for _, u := range unsched {
		for _, c := range u.Classes {
			fs, ok := points[c]
			if !ok {
				return "" // a node-side or unknown reason: report only
			}
			if t.Has(fs...) {
				matched = true
			}
		}
	}
	if !matched {
		return ""
	}
	return strings.Join(sched, "+")
}

func envMap(e []envVar) map[string]string {
	m := map[string]string{}
	for _, v := range e {
		m[v.Name] = v.Value
		if v.ValueFrom != nil {
			b, _ := json.Marshal(v.ValueFrom)
			m[v.Name] = "valueFrom:" + string(b)
		}
	}
	return m
}

// Has: the change touched one of these fields.
func (t *TemplateChange) Has(fields ...string) bool {
	if t == nil {
		return false
	}
	for _, f := range t.Fields {
		for _, w := range fields {
			if f == w {
				return true
			}
		}
	}
	return false
}

func (t *TemplateChange) label() string {
	if t == nil {
		return "none"
	}
	return strings.Join(t.Fields, "+")
}
