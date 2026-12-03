package gitops

// Inventory (read-only): every workload of a gitops repository as its environments render it — the scope of a
// horizontal scan (internal/scan, design §6.9). Same layout and renderers as a fix: <app>/app.yaml, a kustomize
// overlay per environment or a Helm chart with values-<env>.yaml; namespace <app>-<env>.

import (
	"fmt"
	"path"
	"sort"
)

// Workload: one rendered workload of one environment.
type Workload struct {
	App, Env, Namespace string
	Kind, Name          string
	Object              map[string]any
	Source              string // how it was rendered ("kustomize build storefront/overlays/zoo")
	// Exposed: a Service of the same environment selects its pods (it serves traffic).
	Exposed bool
	// HPA: a HorizontalPodAutoscaler of the same environment scales it.
	HPA bool
}

// Container: one container of a workload's pod template (plain values).
type Container struct {
	Name string
	Spec map[string]any
}

// Containers: the pod template's containers (a CronJob's job template too), in manifest order.
func (w Workload) Containers() []Container {
	obj := w.Object
	if w.Kind == "CronJob" {
		jt, _ := getAny(obj, "spec", "jobTemplate").(map[string]any)
		obj = jt
	}
	names, byName := containers(obj)
	out := make([]Container, 0, len(names))
	for _, n := range names {
		out = append(out, Container{Name: n, Spec: byName[n]})
	}
	return out
}

// Replicas: spec.replicas (1 when not set; 0, false for kinds without replicas).
func (w Workload) Replicas() (int, bool) {
	switch w.Kind {
	case "Deployment", "StatefulSet", "Rollout":
	default:
		return 0, false
	}
	v := getAny(w.Object, "spec", "replicas")
	if v == nil {
		return 1, true
	}
	n, ok := toFloat(v)
	if !ok {
		return 1, true
	}
	return int(n), true
}

// Get: the scalar at keys inside a container or workload spec ("" when absent).
func Get(m map[string]any, keys ...string) string { return getPath(m, keys...) }

// GetAny: the value at keys ("" / nil when absent).
func GetAny(m map[string]any, keys ...string) any { return getAny(m, keys...) }

// MemBytes / MilliCPU: a manifest quantity's size (false when absent or not parsable).
func MemBytes(q string) (int64, bool) { return size("x.memory", q) }
func MilliCPU(q string) (int64, bool) { return size("x.cpu", q) }

// Inventory renders every environment of every application of the repository at root. An environment that does
// not render is reported in errs and skipped; the others are still returned.
func Inventory(root string) (ws []Workload, errs []error, err error) {
	apps, err := loadApps(root)
	if err != nil {
		return nil, nil, err
	}
	for _, a := range apps {
		for _, e := range a.Environments {
			for _, c := range a.Components {
				loc := &location{app: a, env: e.Name, comp: c, name: a.Name}
				switch {
				case c.Kustomize != "" && c.Helm == "":
					ov, err := clean(path.Join(a.Dir, c.Kustomize, e.Name))
					if err != nil {
						errs = append(errs, err)
						continue
					}
					if kustomizationFile(root, ov) == "" {
						continue // this component has no overlay for the environment
					}
					loc.overlay = ov
				case c.Helm != "" && c.Kustomize == "":
					if err := loc.resolveHelm(root); err != nil {
						errs = append(errs, err)
						continue
					}
				default:
					continue
				}
				objs, src, err := renderEnv(root, loc)
				if err != nil {
					errs = append(errs, fmt.Errorf("%s/%s: %w", a.Dir, e.Name, err))
					continue
				}
				ws = append(ws, inventoryOf(objs, a.Name, e.Name, src)...)
			}
		}
	}
	sort.SliceStable(ws, func(i, j int) bool {
		if ws[i].Namespace != ws[j].Namespace {
			return ws[i].Namespace < ws[j].Namespace
		}
		return ws[i].Name < ws[j].Name
	})
	return ws, errs, nil
}

// inventoryOf: the workloads of one rendered environment, with Services / HPAs matched to them.
func inventoryOf(objs []map[string]any, app, env, src string) []Workload {
	var out []Workload
	var selectors []map[string]any
	hpas := map[string]bool{}
	for _, o := range objs {
		switch k, _ := o["kind"].(string); k {
		case "Service":
			if sel, ok := getAny(o, "spec", "selector").(map[string]any); ok && len(sel) > 0 {
				selectors = append(selectors, sel)
			}
		case "HorizontalPodAutoscaler":
			if n := getPath(o, "spec", "scaleTargetRef", "name"); n != "" {
				hpas[n] = true
			}
		}
	}
	for _, o := range objs {
		k, _ := o["kind"].(string)
		if _, ok := workloadKinds[k]; !ok && k != "CronJob" {
			continue
		}
		name := getPath(o, "metadata", "name")
		w := Workload{App: app, Env: env, Namespace: app + "-" + env, Kind: k, Name: name, Object: o, Source: src, HPA: hpas[name]}
		labels, _ := getAny(o, "spec", "template", "metadata", "labels").(map[string]any)
		for _, sel := range selectors {
			match := len(labels) > 0
			for sk, sv := range sel {
				if fmt.Sprint(labels[sk]) != fmt.Sprint(sv) {
					match = false
				}
			}
			if match {
				w.Exposed = true
			}
		}
		out = append(out, w)
	}
	return out
}

// AppDir: the directory (relative, slash-separated) of the application whose environment is namespace
// (<app>-<env>), "" when no app.yaml registers it.
func AppDir(root, namespace string) (string, error) {
	apps, err := loadApps(root)
	if err != nil {
		return "", err
	}
	for _, a := range apps {
		for _, e := range a.Environments {
			if a.Name+"-"+e.Name == namespace {
				return a.Dir, nil
			}
		}
	}
	return "", nil
}
