package gitops

// Rendering (read-only): the target workload as the environment would deploy it — `kustomize build` of the
// environment's overlay (kustomize, else `kubectl kustomize`) or `helm template` of the chart with that
// environment's values. Two uses:
//
//   - context for the diagnosis (Render + SpecText): probes, env, image, resources, replicas of the target;
//   - the dry-run of a fix (Validate, called by Apply after writing): the changed environment must still render
//     and the workload must still be in it with the changed values valid. A build error refuses the fix.
//
// Without a renderer on PATH the base manifest is used (Render) and the dry-run is skipped (Validate says so in
// the summary): the plugin's own checks still apply.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Rendered: the target workload of one environment.
type Rendered struct {
	Kind, Name string
	Object     map[string]any
	Source     string // how it was obtained (Chinese): "kustomize build storefront/overlays/zoo" ...
	Rendered   bool   // false: the base manifest (no renderer available)
}

// renderTimeout bounds one kustomize / helm run.
const renderTimeout = 60 * time.Second

// errNoRenderer: neither kustomize nor kubectl (helm) is on PATH.
var errNoRenderer = errors.New("没有渲染工具(kustomize / kubectl / helm)")

// Render: the target workload (namespace <app>-<env>, workload name) of the repository at root.
func Render(root, namespace, name string) (*Rendered, error) {
	loc, err := resolve(root, namespace, name)
	if err != nil {
		return nil, err
	}
	objs, src, err := renderEnv(root, loc)
	if errors.Is(err, errNoRenderer) {
		if loc.base == nil {
			return nil, err
		}
		return &Rendered{Kind: loc.kind, Name: loc.name, Object: loc.base, Source: "base 清单 " + loc.baseFile + "(没有渲染工具, overlay 的修改没有算进去)"}, nil
	}
	if err != nil {
		return nil, err
	}
	o := pick(objs, loc)
	if o == nil {
		return nil, refuse("%s 的结果里没有 workload %s", src, name)
	}
	k, _ := o["kind"].(string)
	return &Rendered{Kind: k, Name: name, Object: o, Source: src, Rendered: true}, nil
}

// RenderAll: every object of the target's environment (namespace <app>-<env>) as the repository at root renders it
// — the desired state the drift check compares the cluster with (kubestate.Drift). Without a renderer: an error
// (the base manifests alone are not the environment).
func RenderAll(root, namespace, name string) ([]map[string]any, error) {
	loc, err := resolve(root, namespace, name)
	if err != nil {
		return nil, err
	}
	objs, _, err := renderEnv(root, loc)
	return objs, err
}

// Validate: the dry-run of a written fix. "" = rendered fine; a note when it could not be checked.
func Validate(root string, loc *location) (string, error) {
	objs, src, err := renderEnv(root, loc)
	if errors.Is(err, errNoRenderer) {
		return "(没有渲染工具, 没有做渲染检查)", nil
	}
	if err != nil {
		return "", refuse("改完之后 %v", err)
	}
	o := pick(objs, loc)
	if o == nil {
		return "", refuse("改完之后 %s 的结果里没有 workload %s", src, loc.name)
	}
	if err := sane(o); err != nil {
		return "", refuse("改完之后渲染出的 %s/%s 不合法: %v", loc.kind, loc.name, err)
	}
	return "", nil
}

// sane: the invariants Kubernetes' admission would reject, on the rendered workload (requests ≤ limits).
func sane(o map[string]any) error {
	_, byName := containers(o)
	names := make([]string, 0, len(byName))
	for n := range byName {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		c := byName[n]
		for _, r := range []string{"cpu", "memory"} {
			req, rok := size("requests."+r, getPath(c, "resources", "requests", r))
			lim, lok := size("limits."+r, getPath(c, "resources", "limits", r))
			if rok && lok && req > lim {
				return fmt.Errorf("容器 %s 的 requests.%s 大于 limits.%s", n, r, r)
			}
		}
	}
	return nil
}

func pick(objs []map[string]any, loc *location) map[string]any {
	for _, o := range objs {
		k, _ := o["kind"].(string)
		md, _ := o["metadata"].(map[string]any)
		n, _ := md["name"].(string)
		if n == loc.name && (loc.kind == "" || k == loc.kind) {
			if _, ok := workloadKinds[k]; ok || k == "CronJob" {
				return o
			}
		}
	}
	return nil
}

// renderEnv renders the target's environment.
func renderEnv(root string, loc *location) ([]map[string]any, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), renderTimeout)
	defer cancel()
	var cmd *exec.Cmd
	var src string
	switch {
	case loc.overlay != "":
		dir := filepath.Join(root, filepath.FromSlash(loc.overlay))
		src = "kustomize build " + loc.overlay
		if p, err := exec.LookPath("kustomize"); err == nil {
			cmd = exec.CommandContext(ctx, p, "build", dir)
		} else if p, err := exec.LookPath("kubectl"); err == nil {
			cmd = exec.CommandContext(ctx, p, "kustomize", dir)
		}
	case loc.chart != "":
		src = "helm template " + loc.chart + " -f " + loc.valuesFile
		if p, err := exec.LookPath("helm"); err == nil {
			cmd = exec.CommandContext(ctx, p, "template", loc.name, filepath.Join(root, filepath.FromSlash(loc.chart)),
				"-f", filepath.Join(root, filepath.FromSlash(loc.valuesFile)))
		}
	}
	if cmd == nil {
		return nil, src, errNoRenderer
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 300 {
			msg = msg[:300] + "…"
		}
		return nil, src, fmt.Errorf("%s 失败: %v: %s", src, err, msg)
	}
	var objs []map[string]any
	dec := yaml.NewDecoder(bytes.NewReader(out))
	for {
		var n yaml.Node
		err := dec.Decode(&n)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, src, fmt.Errorf("%s 的输出不是 YAML: %v", src, err)
		}
		if m, ok := toAny(&n).(map[string]any); ok {
			objs = append(objs, m)
		}
	}
	return objs, src, nil
}

// secretish: env names whose literal values are never shown.
func secretish(name string) bool {
	u := strings.ToUpper(name)
	for _, s := range []string{"PASSWORD", "PASSWD", "SECRET", "TOKEN", "KEY", "CREDENTIAL", "AUTH"} {
		if strings.Contains(u, s) {
			return true
		}
	}
	return false
}

// redactValue hides a password inside a URL (scheme://user:pass@host → scheme://user:***@host).
func redactValue(v string) string {
	i := strings.Index(v, "://")
	if i < 0 {
		return v
	}
	rest := v[i+3:]
	at := strings.Index(rest, "@")
	if at < 0 {
		return v
	}
	cred := rest[:at]
	if u, _, ok := strings.Cut(cred, ":"); ok {
		return v[:i+3] + u + ":***" + rest[at:]
	}
	return v
}

// SpecText: the parts of a workload that matter for a diagnosis and a fix, in plain lines (no secret values:
// secret references by name only, secret-looking literals and URL passwords hidden).
func (r *Rendered) SpecText() string {
	var b strings.Builder
	o := r.Object
	fmt.Fprintf(&b, "%s %s (%s)\n", r.Kind, r.Name, r.Source)
	spec, _ := o["spec"].(map[string]any)
	if v := getPath(o, "spec", "replicas"); v != "" {
		fmt.Fprintf(&b, "replicas: %s\n", v)
	} else if spec != nil && r.Kind != "CronJob" && r.Kind != "DaemonSet" {
		b.WriteString("replicas: (not set: 1)\n")
	}
	tplObj := o
	if r.Kind == "CronJob" {
		tplObj, _ = getAny(o, "spec", "jobTemplate").(map[string]any)
	}
	// pod-level fields that decide where / whether the pods run and how they resolve names (held-out zoo: the
	// model ruled faults in these fields out because it could not see them); only the ones that are set
	if ps, _ := getAny(tplObj, "spec", "template", "spec").(map[string]any); ps != nil {
		for _, k := range []string{"nodeSelector", "affinity", "tolerations", "dnsPolicy", "dnsConfig", "serviceAccountName", "hostNetwork"} {
			if v := ps[k]; v != nil {
				fmt.Fprintf(&b, "%s: %s\n", k, flowString(v))
			}
		}
		if vols, _ := ps["volumes"].([]any); len(vols) > 0 {
			parts := make([]string, 0, len(vols))
			for _, v := range vols {
				parts = append(parts, volumeText(v))
			}
			fmt.Fprintf(&b, "volumes: %s\n", strings.Join(parts, "; "))
		}
		if ics, _ := ps["initContainers"].([]any); len(ics) > 0 {
			for _, ic := range ics {
				c, _ := ic.(map[string]any)
				fmt.Fprintf(&b, "initContainer %s: image %s", getPath(c, "name"), getPath(c, "image"))
				for _, k := range []string{"command", "args"} {
					if v := getAny(c, k); v != nil {
						fmt.Fprintf(&b, ", %s %s", k, redactValue(flowString(v)))
					}
				}
				b.WriteString("\n")
			}
		}
	}
	names, byName := containers(tplObj)
	for _, n := range names {
		c := byName[n]
		fmt.Fprintf(&b, "container %s:\n", n)
		if img := getPath(c, "image"); img != "" {
			fmt.Fprintf(&b, "  image: %s\n", img)
		}
		for _, k := range []string{"command", "args"} {
			if v := getAny(c, k); v != nil {
				fmt.Fprintf(&b, "  %s: %s\n", k, flowString(v))
			}
		}
		if env, _ := c["env"].([]any); len(env) > 0 {
			b.WriteString("  env:\n")
			for _, e := range env {
				m, _ := e.(map[string]any)
				name, _ := m["name"].(string)
				switch {
				case m["valueFrom"] != nil:
					fmt.Fprintf(&b, "    %s: from %s\n", name, flowString(m["valueFrom"]))
				case secretish(name):
					fmt.Fprintf(&b, "    %s: (literal, hidden)\n", name)
				default:
					fmt.Fprintf(&b, "    %s: %q\n", name, redactValue(fmt.Sprint(m["value"])))
				}
			}
		}
		if v := getAny(c, "ports"); v != nil {
			fmt.Fprintf(&b, "  ports: %s\n", flowString(v))
		}
		for _, p := range []string{"livenessProbe", "readinessProbe", "startupProbe"} {
			if v := getAny(c, p); v != nil {
				fmt.Fprintf(&b, "  %s: %s\n", p, flowString(v))
			} else {
				fmt.Fprintf(&b, "  %s: (none)\n", p)
			}
		}
		if v := getAny(c, "resources"); v != nil {
			fmt.Fprintf(&b, "  resources: %s\n", flowString(v))
		} else {
			b.WriteString("  resources: (none)\n")
		}
	}
	return b.String()
}

// volumeText: a volume's name and source kind with the referenced object (a PVC's claimName, a Secret's /
// ConfigMap's name), never its content.
func volumeText(v any) string {
	m, _ := v.(map[string]any)
	name, _ := m["name"].(string)
	for _, k := range []string{"persistentVolumeClaim", "secret", "configMap", "emptyDir", "hostPath", "projected", "downwardAPI", "ephemeral"} {
		src, ok := m[k]
		if !ok {
			continue
		}
		ref := ""
		if sm, _ := src.(map[string]any); sm != nil {
			for _, rk := range []string{"claimName", "secretName", "name", "path"} {
				if r, _ := sm[rk].(string); r != "" {
					ref = " " + r
					break
				}
			}
		}
		return fmt.Sprintf("%s (%s%s)", name, k, ref)
	}
	return name
}

// flowString: a value as compact one-line YAML-ish text.
func flowString(v any) string {
	switch x := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, k+": "+flowString(x[k]))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	case []any:
		parts := make([]string, 0, len(x))
		for _, e := range x {
			parts = append(parts, flowString(e))
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case nil:
		return "null"
	default:
		return fmt.Sprint(x)
	}
}
