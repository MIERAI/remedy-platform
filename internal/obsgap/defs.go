package obsgap

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// DefaultDefsGlob: where an slo-platform instance registers its applications (gitops-manifests:
// <app>/app.yaml; the slo-platform repository's own examples use examples/<app>/app.yaml).
const DefaultDefsGlob = "*/app.yaml"

// SLI: the parts of an SLO's indicator the absent() alert is about.
type SLI struct {
	Metric   string `yaml:"metric"`
	Matchers string `yaml:"matchers"`
}

// SLO: one entry of app.yaml `slos:` (slo-platform docs/app-yaml.md), only what the gap check needs.
type SLO struct {
	Name         string   `yaml:"name"`
	Environments []string `yaml:"environments"`
	Availability *SLI     `yaml:"availability"`
	Latency      *SLI     `yaml:"latency"`
	Age          *SLI     `yaml:"age"`
	Bool         *SLI     `yaml:"bool"`
	Ratio        *struct {
		Errors SLI `yaml:"errors"`
		Total  SLI `yaml:"total"`
	} `yaml:"ratio"`
	Probe *struct {
		Service string `yaml:"service"`
	} `yaml:"probe"`
}

// App: one app.yaml.
type App struct {
	File         string // relative to the definitions root
	Name         string `yaml:"name"`
	Environments []struct {
		Name string `yaml:"name"`
	} `yaml:"environments"`
	SLOs     []SLO `yaml:"slos"`
	Capacity *struct {
		SLOs []string `yaml:"slos"`
	} `yaml:"capacity"`
}

// Envs: the application's environment names.
func (a App) Envs() []string {
	var out []string
	for _, e := range a.Environments {
		out = append(out, e.Name)
	}
	return out
}

// Namespace: where an environment of the app runs (slo-platform: <app>-<env>).
func (a App) Namespace(env string) string { return a.Name + "-" + env }

// EnvOf: the environment of a namespace of this app ("" when it is not one).
func (a App) EnvOf(namespace string) string {
	for _, e := range a.Envs() {
		if a.Namespace(e) == namespace {
			return e
		}
	}
	return ""
}

// SLOEnvs: the environments an SLO renders in (its own list, else all of the app's).
func (a App) SLOEnvs(s SLO) []string {
	if len(s.Environments) > 0 {
		return s.Environments
	}
	return a.Envs()
}

// Defs: the SLO definitions of an slo-platform instance (read from a checkout, read-only).
type Defs struct {
	Root string
	Apps []App
}

// LoadDefs reads every app.yaml under root matching glob ("" = DefaultDefsGlob). A file that does not
// parse is skipped with its error in the second result (one broken app does not hide the others).
func LoadDefs(root, glob string) (*Defs, []error) {
	if glob == "" {
		glob = DefaultDefsGlob
	}
	paths, err := filepath.Glob(filepath.Join(root, glob))
	if err != nil {
		return nil, []error{err}
	}
	sort.Strings(paths)
	d := &Defs{Root: root}
	var errs []error
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		var a App
		if err := yaml.Unmarshal(b, &a); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", p, err))
			continue
		}
		if a.Name == "" {
			continue
		}
		a.File, _ = filepath.Rel(root, p)
		d.Apps = append(d.Apps, a)
	}
	return d, errs
}

// Find: the app and SLO behind an SLO id as Pyrra names it (<app>-<slo name>, the alert label slo).
func (d *Defs) Find(id string) (*App, *SLO) {
	if d == nil {
		return nil, nil
	}
	for i := range d.Apps {
		a := &d.Apps[i]
		if !strings.HasPrefix(id, a.Name+"-") {
			continue
		}
		for j := range a.SLOs {
			if a.Name+"-"+a.SLOs[j].Name == id {
				return a, &a.SLOs[j]
			}
		}
	}
	return nil, nil
}

// AppOfNamespace: the app a namespace belongs to (nil when none).
func (d *Defs) AppOfNamespace(ns string) *App {
	if d == nil {
		return nil
	}
	for i := range d.Apps {
		if d.Apps[i].EnvOf(ns) != "" {
			return &d.Apps[i]
		}
	}
	return nil
}

// Selector: the series whose absence the SLO's absent() alert reports, in a namespace (slo-platform's
// platform/slo template: availability → the total counter, latency → <metric>_count, ratio → total,
// age / bool → the metric itself, probe → probe_success of its Probe).
func (a App) Selector(s SLO, namespace string) (Selector, error) {
	var metric, matchers string
	switch {
	case s.Availability != nil:
		metric, matchers = s.Availability.Metric, s.Availability.Matchers
	case s.Latency != nil:
		metric, matchers = s.Latency.Metric+"_count", s.Latency.Matchers
	case s.Ratio != nil:
		metric, matchers = s.Ratio.Total.Metric, s.Ratio.Total.Matchers
	case s.Age != nil:
		metric, matchers = s.Age.Metric, s.Age.Matchers
	case s.Bool != nil:
		metric, matchers = s.Bool.Metric, s.Bool.Matchers
	case s.Probe != nil:
		return Selector{Metric: "probe_success", Matchers: []Matcher{{"namespace", "=", namespace}, {"slo_probe", "=", a.Name + "-" + s.Name}}}, nil
	default:
		return Selector{}, fmt.Errorf("slo %s: no indicator the gap check knows", s.Name)
	}
	ms, err := ParseMatchers(matchers)
	if err != nil {
		return Selector{}, fmt.Errorf("slo %s: %w", s.Name, err)
	}
	return Selector{Metric: metric, Matchers: append([]Matcher{{"namespace", "=", namespace}}, ms...)}, nil
}
