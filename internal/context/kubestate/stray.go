package kubestate

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// Undeclared objects (design: evidence PR-C). Drift compares what the repository declares with the cluster; an object
// the repository does not declare at all — a hand-made copy of a workload, a Job or CronJob left behind by an
// experiment, a stray Service — is invisible to it, yet it can be the cause (a leftover CronJob that eats memory every
// few minutes). Strays lists them, from the same snapshot and the same rendered desired state, so it exists only when
// a desired state is known (without one "not declared" cannot be told).
//
// A live object is a stray when its kind is one the repository's environment declares (Deployment, StatefulSet,
// Service, CronJob, Job), its name is not in the desired state, it has no owner (children of an operator, a CronJob's
// Jobs, a StatefulSet's headless Service are someone else's responsibility), and no gitops applier ever wrote it (an
// object an applier wrote but the repository no longer declares is a pruning question, not a hand-made object).
// Strays are not drift findings: the drift labels feed the resync rule, and a stray has nothing to resync to.
//
// Bounds: at most strayMax objects in the text, every summary cut to straySummaryLen characters and redacted.
const (
	strayMax        = 5
	straySummaryLen = 200
)

// Batch: a Job or CronJob (the fields Strays reads).
type Batch struct {
	Kind     string
	Metadata meta `json:"metadata"`
	Spec     struct {
		Schedule    string `json:"schedule"`
		Suspend     *bool  `json:"suspend"`
		Parallelism *int   `json:"parallelism"`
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
	} `json:"spec"`
}

// StrayFinding: one live object the repository does not declare.
type StrayFinding struct {
	Kind, Name string
	Summary    string // what it runs, cut and redacted
	CreatedAt  time.Time
	Recent     bool   // created after the lookback start
	By         string // field manager that created it ("" = unknown)
}

func (s StrayFinding) String() string { return s.Kind + "/" + s.Name }

func (b Batch) podSpec() podSpec {
	if b.Kind == "CronJob" {
		return b.Spec.JobTemplate.Spec.Template.Spec
	}
	return b.Spec.Template.Spec
}

// runs: containers' images and the first container's command, redacted.
func runs(sp podSpec) string {
	var imgs []string
	for _, c := range sp.Containers {
		imgs = append(imgs, c.Image)
	}
	out := "image " + strings.Join(imgs, ", ")
	if len(sp.Containers) > 0 {
		c := sp.Containers[0]
		if cmd := strings.Join(append(append([]string(nil), c.Command...), c.Args...), " "); cmd != "" {
			out += ", command: " + truncate(redact(cmd), 100)
		}
	}
	return out
}

// Strays compares the snapshot with the desired objects. nil desired = cannot tell (no result).
func (s *Snapshot) Strays(desired []map[string]any, since time.Time) []StrayFinding {
	if len(desired) == 0 {
		return nil
	}
	declared := map[string]bool{}
	for _, o := range desired {
		kind, _ := o["kind"].(string)
		md, _ := o["metadata"].(map[string]any)
		if name, _ := md["name"].(string); name != "" {
			declared[kind+"/"+name] = true
		}
	}
	var out []StrayFinding
	add := func(kind string, m meta, summary string) {
		if declared[kind+"/"+m.Name] || len(m.OwnerReferences) > 0 || m.DeletionTimestamp != nil {
			return
		}
		by, applied := s.creator(m)
		if applied {
			return
		}
		out = append(out, StrayFinding{Kind: kind, Name: m.Name, Summary: truncate(summary, straySummaryLen),
			CreatedAt: m.CreationTimestamp, Recent: m.CreationTimestamp.After(since), By: by})
	}
	for _, w := range s.Workloads {
		sum := fmt.Sprintf("%d replicas, %s", w.desired(), runs(w.Spec.Template.Spec))
		add(w.Kind, w.Metadata, sum)
	}
	for _, v := range s.Services {
		if v.Metadata.Name != "kubernetes" {
			add("Service", v.Metadata, "selector "+labelText(v.Spec.Selector, nil))
		}
	}
	for _, b := range s.Batches {
		sum := runs(b.podSpec())
		if b.Kind == "CronJob" {
			state := "active"
			if b.Spec.Suspend != nil && *b.Spec.Suspend {
				state = "suspended"
			}
			sum = fmt.Sprintf("schedule %q (%s), %s", b.Spec.Schedule, state, sum)
		}
		add(b.Kind, b.Metadata, sum)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Recent != out[j].Recent {
			return out[i].Recent
		}
		return out[i].String() < out[j].String()
	})
	return out
}

// creator: the field manager that wrote the object first, and whether a gitops applier wrote it at all.
func (s *Snapshot) creator(m meta) (by string, applied bool) {
	var first *managedEntry
	for i := range m.ManagedFields {
		e := &m.ManagedFields[i]
		if e.Subresource != "" {
			continue
		}
		for _, a := range orDefault(s.Appliers, DefaultAppliers) {
			if e.Manager == a {
				return e.Manager, true
			}
		}
		if first == nil || (e.Time != nil && (first.Time == nil || e.Time.Before(*first.Time))) {
			first = e
		}
	}
	if first != nil {
		by = first.Manager
	}
	return by, false
}

func orDefault(x, d []string) []string {
	if x == nil {
		return d
	}
	return x
}

// strayText: the Stray lines of Facts.Text (at most strayMax; old ones only when something else is notable).
func (f Facts) strayLines(other bool) []string {
	var recent, old []StrayFinding
	for _, s := range f.Strays {
		if s.Recent {
			recent = append(recent, s)
		} else {
			old = append(old, s)
		}
	}
	list := recent
	if len(recent) > 0 || other {
		list = append(list, old...)
	}
	var out []string
	for i, s := range list {
		if i == strayMax {
			out = append(out, fmt.Sprintf("+%d more objects the repository does not declare", len(list)-i))
			break
		}
		by := ""
		if s.By != "" {
			by = ", created by " + s.By
		}
		age := "older than the lookback"
		if s.Recent {
			age = "shortly before the symptom"
		}
		out = append(out, fmt.Sprintf("Stray: %s %s exists in namespace %s but the gitops repository does not declare it "+
			"(created %s, %s%s): %s", s.Kind, s.Name, f.Namespace, s.CreatedAt.UTC().Format(time.RFC3339), age, by, s.Summary))
	}
	return out
}

// RecentStrays: strays created after Since.
func (f Facts) RecentStrays() []StrayFinding {
	var out []StrayFinding
	for _, s := range f.Strays {
		if s.Recent {
			out = append(out, s)
		}
	}
	return out
}
