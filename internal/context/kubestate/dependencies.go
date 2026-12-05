package kubestate

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// Dependencies (design §6.19): the Services the target's containers are configured to call — host names in env values
// (…_HOST / _ADDR / _URL / _ENDPOINT / _SERVICE / _ADDRESS) and in args — and their state: the Service does not exist,
// exists without a Ready endpoint, or is Ready. A caller that errors on a dependency whose Service vanished or has no
// endpoints has its cause named by the platform; a caller that fails on a dependency the Kubernetes API calls healthy
// points at the dependency's behaviour (wrong answers, not unavailability) — a candidate the diagnoser checks.

// Dependency: one Service the target names.
type Dependency struct {
	Service, Namespace string
	From               string // where it is named (env name / args)
	Exists             bool
	ReadyEndpoints     int
}

// Broken: the Service is missing or has no Ready endpoint.
func (d Dependency) Broken() bool { return !d.Exists || d.ReadyEndpoints == 0 }

var (
	depEnvRe  = regexp.MustCompile(`(?i)(HOST|ADDR|ADDRESS|URL|URI|ENDPOINT|SERVICE|SERVER)S?$`)
	depURLRe  = regexp.MustCompile(`^[a-z][a-z0-9+.-]*://(?:[^@/]*@)?([a-z0-9]([-a-z0-9]*[a-z0-9])?)(?:\.([a-z0-9]([-a-z0-9]*[a-z0-9])?))?(?:\.svc(?:\.cluster\.local)?)?(?::[0-9]+)?(?:/.*)?$`)
	depHostRe = regexp.MustCompile(`^([a-z0-9]([-a-z0-9]*[a-z0-9])?)(?:\.([a-z0-9]([-a-z0-9]*[a-z0-9])?))?(?:\.svc(?:\.cluster\.local)?)?(?::[0-9]+)?$`)
)

// hostOf: the in-cluster Service a value names ("" = none: an IP, localhost, an external name with more dots).
func hostOf(v string) (svc, ns string) {
	v = strings.TrimSpace(strings.ToLower(v))
	m := depURLRe.FindStringSubmatch(v)
	if m == nil {
		m = depHostRe.FindStringSubmatch(v)
		if m == nil || !strings.Contains(v, ":") && !strings.Contains(v, ".svc") { // a bare word is no host
			return "", ""
		}
	}
	svc, ns = m[1], m[3]
	if svc == "localhost" || regexp.MustCompile(`^[0-9]+$`).MatchString(svc) {
		return "", ""
	}
	return svc, ns
}

func (s *Snapshot) dependencies(w *Workload, namespace string) []Dependency {
	seen := map[string]*Dependency{}
	add := func(v, from string) {
		svc, ns := hostOf(v)
		if svc == "" || svc == w.Metadata.Name {
			return
		}
		if ns == "" {
			ns = namespace
		}
		if ns != namespace { // only the namespace this snapshot read
			return
		}
		if _, ok := seen[svc]; !ok {
			seen[svc] = &Dependency{Service: svc, Namespace: ns, From: from}
		}
	}
	for _, c := range w.Spec.Template.Spec.Containers {
		for _, e := range c.Env {
			if depEnvRe.MatchString(e.Name) {
				add(e.Value, "env "+e.Name)
			}
		}
		for _, a := range append(append([]string(nil), c.Command...), c.Args...) {
			for _, part := range strings.FieldsFunc(a, func(r rune) bool { return r == '=' || r == ' ' || r == ',' }) {
				if strings.Contains(part, "://") || strings.Contains(part, ".svc") {
					add(part, "args")
				}
			}
		}
	}
	var out []Dependency
	for _, d := range seen {
		for _, sv := range s.Services {
			if sv.Metadata.Name == d.Service {
				d.Exists = true
			}
		}
		for _, sl := range s.Slices {
			if sl.Metadata.Labels["kubernetes.io/service-name"] != d.Service {
				continue
			}
			for _, e := range sl.Endpoints {
				if e.Conditions.Ready == nil || *e.Conditions.Ready {
					d.ReadyEndpoints++
				}
			}
		}
		out = append(out, *d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Service < out[j].Service })
	return out
}

func (f Facts) brokenDependencies() []Dependency {
	var out []Dependency
	for _, d := range f.Dependencies {
		if d.Broken() {
			out = append(out, d)
		}
	}
	return out
}

// dependencyText: the lines for k8s_state (broken dependencies only — a list of healthy ones is no fact about a fault).
func (f Facts) dependencyText() string {
	var b strings.Builder
	for _, d := range f.brokenDependencies() {
		state := "has no Ready endpoint"
		if !d.Exists {
			state = "does not exist (the name does not resolve in the cluster)"
		}
		fmt.Fprintf(&b, "Dependency: %s names Service %s (%s), which %s — the target's calls to it fail.\n", f.Target, d.Service, d.From, state)
	}
	return b.String()
}
