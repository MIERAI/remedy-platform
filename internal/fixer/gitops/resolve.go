package gitops

// Resolution: target (namespace, workload name) → application, environment, component, workload and
// the file the change belongs in. The repository layout is the one of gitops-manifests:
//
//	<app>/app.yaml                 name, environments[], components[] {name, kustomize: <dir> | helm: <dir>},
//	                               services[] {name, component, workload: {kind, name, container}}
//	namespace                      <name>-<env> (apps/applications.yaml)
//	kustomize component            <app>/<dir>/<env>/kustomization.yaml (an overlay; its resources: the base)
//	helm component                 chart <app>/<dir>/chart, values <app>/<dir>/values-<env>.yaml

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/i18n"
	"gopkg.in/yaml.v3"
)

type appDesc struct {
	Dir          string // directory relative to the repo root
	Name         string `yaml:"name"`
	Environments []struct {
		Name string `yaml:"name"`
	} `yaml:"environments"`
	Components []component `yaml:"components"`
	Services   []struct {
		Name      string `yaml:"name"`
		Component string `yaml:"component"`
		Workload  struct {
			Kind      string `yaml:"kind"`
			Name      string `yaml:"name"`
			Container string `yaml:"container"`
		} `yaml:"workload"`
	} `yaml:"services"`
}

type component struct {
	Name      string `yaml:"name"`
	Kustomize string `yaml:"kustomize"`
	Helm      string `yaml:"helm"`
}

// workloadKinds: kinds with a pod template. Built-in kinds get strategic-merge patches; others (Argo
// Rollouts' Rollout) JSON patches: kustomize has no merge keys for custom resources and would replace
// the whole containers list.
var workloadKinds = map[string]string{"Deployment": "apps/v1", "StatefulSet": "apps/v1", "DaemonSet": "apps/v1", "Rollout": "argoproj.io/v1alpha1"}

func builtin(kind string) bool {
	return kind == "Deployment" || kind == "StatefulSet" || kind == "DaemonSet"
}

// errAmbiguous / errRefused classify refusals for tests and messages.
var (
	errAmbiguous = errors.New("目标不明确")
	errRefused   = errors.New("拒绝")
)

func ambiguous(format string, a ...any) error {
	return classified{errAmbiguous, i18n.T("gx.ambiguous") + ": " + fmt.Sprintf(format, a...)}
}

func refuse(format string, a ...any) error {
	return classified{errRefused, i18n.T("gx.refused") + ": " + fmt.Sprintf(format, a...)}
}

// classified: a refusal whose message is in the configured language (decided when it is made, not at package init)
// and which still matches errAmbiguous / errRefused with errors.Is.
type classified struct {
	kind error
	msg  string
}

func (c classified) Error() string { return c.msg }
func (c classified) Unwrap() error { return c.kind }

// loadApps reads every <dir>/app.yaml one level below the root (the ApplicationSet's */app.yaml).
func loadApps(root string) ([]*appDesc, error) {
	ents, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	var out []*appDesc
	for _, e := range ents {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(root, e.Name(), "app.yaml"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		a := &appDesc{Dir: e.Name()}
		if err := yaml.Unmarshal(b, a); err != nil {
			return nil, fmt.Errorf("%s/app.yaml: %w", e.Name(), err)
		}
		if a.Name == "" {
			a.Name = e.Name()
		}
		out = append(out, a)
	}
	return out, nil
}

// location: where a target lives.
type location struct {
	app       *appDesc
	env       string
	comp      component
	service   string
	kind      string // workload kind ("" until known)
	name      string // workload name
	container string // from app.yaml (may be "")

	// kustomize
	overlay    string // overlay dir, relative to the repo root (slash-separated)
	apiVersion string
	baseFile   string         // where the workload is defined (relative)
	base       map[string]any // the workload as defined in the base
	hpa        string         // an HPA scaling it ("" = none)

	// helm
	chart      string // chart dir (relative)
	valuesFile string // values-<env>.yaml (relative)
	template   string // the template defining the workload (relative)
}

// resolve finds the application, environment, service and component of the target.
func resolve(root, namespace, workload string) (*location, error) {
	if namespace == "" {
		return nil, refuse("目标没有 namespace,判断不了是哪个环境")
	}
	if workload == "" {
		return nil, refuse("目标没有 workload 名(target.name)")
	}
	apps, err := loadApps(root)
	if err != nil {
		return nil, err
	}
	type hit struct {
		app *appDesc
		env string
	}
	var hits []hit
	for _, a := range apps {
		for _, e := range a.Environments {
			if a.Name+"-"+e.Name == namespace {
				hits = append(hits, hit{a, e.Name})
			}
		}
	}
	switch len(hits) {
	case 0:
		return nil, refuse("没有 app.yaml 登记 namespace %s(<app>-<env>)", namespace)
	case 1:
	default:
		var names []string
		for _, h := range hits {
			names = append(names, h.app.Dir+"("+h.env+")")
		}
		return nil, ambiguous("namespace %s 对应多个应用 / 环境: %s", namespace, strings.Join(names, ", "))
	}
	a, env := hits[0].app, hits[0].env
	loc := &location{app: a, env: env, name: workload}

	// the service whose workload this is (workload.name defaults to the service name)
	var svc []int
	for i, s := range a.Services {
		n := s.Workload.Name
		if n == "" {
			n = s.Name
		}
		if n == workload {
			svc = append(svc, i)
		}
	}
	switch {
	case len(svc) > 1:
		return nil, ambiguous("应用 %s 有多个服务的 workload 叫 %s", a.Dir, workload)
	case len(svc) == 1:
		s := a.Services[svc[0]]
		loc.service, loc.kind, loc.container = s.Name, s.Workload.Kind, s.Workload.Container
		comp := s.Component
		if comp == "" && len(a.Components) == 1 {
			comp = a.Components[0].Name
		}
		found := false
		for _, c := range a.Components {
			if c.Name == comp {
				loc.comp, found = c, true
			}
		}
		if !found {
			return nil, refuse("%s/app.yaml: 服务 %s 的 component %q 不存在", a.Dir, s.Name, comp)
		}
	case len(a.Components) == 1: // not a registered service, but only one place it can be
		loc.comp = a.Components[0]
	default:
		return nil, ambiguous("应用 %s 没有 workload 叫 %s 的服务,有多个 component,判断不了写在哪里", a.Dir, workload)
	}
	switch {
	case loc.comp.Kustomize != "" && loc.comp.Helm != "":
		return nil, ambiguous("%s/app.yaml: component %s 同时写了 kustomize 和 helm", a.Dir, loc.comp.Name)
	case loc.comp.Kustomize != "":
		return loc, loc.resolveKustomize(root)
	case loc.comp.Helm != "":
		return loc, loc.resolveHelm(root)
	default:
		return nil, refuse("%s/app.yaml: component %s 既不是 kustomize 也不是 helm", a.Dir, loc.comp.Name)
	}
}

// clean: a relative slash path that stays inside the repo.
func clean(p string) (string, error) {
	c := path.Clean(filepath.ToSlash(p))
	if path.IsAbs(c) || c == ".." || strings.HasPrefix(c, "../") {
		return "", fmt.Errorf("path %q leaves the repository", p)
	}
	return c, nil
}

func kustomizationFile(root, dir string) string {
	for _, n := range []string{"kustomization.yaml", "kustomization.yml", "Kustomization"} {
		if st, err := os.Stat(filepath.Join(root, dir, n)); err == nil && !st.IsDir() {
			return path.Join(dir, n)
		}
	}
	return ""
}

func (l *location) resolveKustomize(root string) error {
	ov, err := clean(path.Join(l.app.Dir, l.comp.Kustomize, l.env))
	if err != nil {
		return err
	}
	if kustomizationFile(root, ov) == "" {
		return refuse("%s 没有 %s 环境的 overlay(%s/kustomization.yaml 不存在)。base 是所有环境共用的,不改 base:请先建 overlay", l.app.Dir, l.env, ov)
	}
	l.overlay = ov
	k, err := loadDoc(filepath.Join(root, kustomizationFile(root, ov)))
	if err != nil {
		return err
	}
	if ns := str(k.root, "namespace"); ns != "" && ns != l.app.Name+"-"+l.env {
		return ambiguous("%s 的 namespace 是 %s,和 app.yaml 推出的 %s-%s 不一致", ov, ns, l.app.Name, l.env)
	}
	// every manifest the overlay builds from (resources and components, recursively; remote ones skipped)
	type found struct {
		file string
		obj  map[string]any
	}
	var hits []found
	seen := map[string]bool{}
	var walk func(dir string, kfile string) error
	walk = func(dir, kfile string) error {
		if seen[dir] {
			return nil
		}
		seen[dir] = true
		kd, err := loadDoc(filepath.Join(root, kfile))
		if err != nil {
			return err
		}
		var refs []string
		for _, key := range []string{"resources", "components", "bases"} {
			if v := get(kd.root, key); v != nil && v.Kind == yaml.SequenceNode {
				for _, c := range v.Content {
					refs = append(refs, c.Value)
				}
			}
		}
		for _, r := range refs {
			if strings.Contains(r, "://") || strings.HasPrefix(r, "github.com/") {
				continue
			}
			p, err := clean(path.Join(dir, r))
			if err != nil {
				return fmt.Errorf("%s: %w", kfile, err)
			}
			if kf := kustomizationFile(root, p); kf != "" {
				if err := walk(p, kf); err != nil {
					return err
				}
				continue
			}
			objs, err := readObjects(filepath.Join(root, p))
			if err != nil {
				return fmt.Errorf("%s: %w", p, err)
			}
			for _, o := range objs {
				kind, _ := o["kind"].(string)
				md, _ := o["metadata"].(map[string]any)
				name, _ := md["name"].(string)
				if _, ok := workloadKinds[kind]; ok && name == l.name && (l.kind == "" || l.kind == kind) {
					hits = append(hits, found{p, o})
				}
				if kind == "HorizontalPodAutoscaler" {
					spec, _ := o["spec"].(map[string]any)
					ref, _ := spec["scaleTargetRef"].(map[string]any)
					if n, _ := ref["name"].(string); n == l.name {
						l.hpa = p
					}
				}
			}
		}
		return nil
	}
	if err := walk(ov, kustomizationFile(root, ov)); err != nil {
		return err
	}
	switch len(hits) {
	case 0:
		return refuse("%s 构建的清单里没有 workload %s", ov, l.name)
	case 1:
	default:
		var fs []string
		for _, h := range hits {
			fs = append(fs, h.obj["kind"].(string)+" in "+h.file)
		}
		return ambiguous("名字是 %s 的 workload 有多个: %s", l.name, strings.Join(fs, ", "))
	}
	l.baseFile, l.base = hits[0].file, hits[0].obj
	l.kind = hits[0].obj["kind"].(string)
	l.apiVersion, _ = hits[0].obj["apiVersion"].(string)
	return nil
}

// readObjects: every YAML document of a file as plain values.
func readObjects(p string) ([]map[string]any, error) {
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	var out []map[string]any
	for {
		var n yaml.Node
		err := dec.Decode(&n)
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		if m, ok := toAny(&n).(map[string]any); ok {
			out = append(out, m)
		}
	}
}

// containers: names of the pod template's containers of a workload object.
func containers(obj map[string]any) ([]string, map[string]map[string]any) {
	var names []string
	byName := map[string]map[string]any{}
	spec, _ := obj["spec"].(map[string]any)
	tpl, _ := spec["template"].(map[string]any)
	ps, _ := tpl["spec"].(map[string]any)
	list, _ := ps["containers"].([]any)
	for _, c := range list {
		m, _ := c.(map[string]any)
		if n, _ := m["name"].(string); n != "" {
			names = append(names, n)
			byName[n] = m
		}
	}
	return names, byName
}

// pickContainer: the requested container, else app.yaml's, else the only one.
func pickContainer(requested, registered string, names []string, where string) (string, error) {
	has := func(n string) bool {
		for _, x := range names {
			if x == n {
				return true
			}
		}
		return false
	}
	switch {
	case requested != "":
		if !has(requested) {
			return "", refuse("%s 没有容器 %s(有: %s)", where, requested, strings.Join(names, ", "))
		}
		return requested, nil
	case registered != "" && has(registered):
		return registered, nil
	case len(names) == 1:
		return names[0], nil
	case len(names) == 0:
		return "", refuse("%s 里找不到容器", where)
	default:
		sorted := append([]string{}, names...)
		sort.Strings(sorted)
		return "", ambiguous("%s 有多个容器(%s),修法没有指定 container", where, strings.Join(sorted, ", "))
	}
}
