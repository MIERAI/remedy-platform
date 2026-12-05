package kubestate

import (
	"reflect"
	"sort"
	"strings"
	"time"
)

// Template change (design §6.8): what the newest ReplicaSet of a Deployment changed against the one before it, when it
// was created after `since` — the release shortly before the symptom, read from the cluster (works whether or not the
// change went through gitops). Fields compared per container: image, command, args, env, resources, liveness /
// readiness / startup probes. An object-state fix (restore the probe, roll the configuration back) undoes exactly that
// change; a symptom fix (more memory, a new probe timing) only works around it.
type TemplateChange struct {
	Container string
	Fields    []string // image | command | args | env | resources | probe
	At        time.Time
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
			return &TemplateChange{Container: c.Name, Fields: fields, At: cur.Metadata.CreationTimestamp}
		}
	}
	return nil
}

func envMap(e []envVar) map[string]string {
	m := map[string]string{}
	for _, v := range e {
		m[v.Name] = v.Value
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
