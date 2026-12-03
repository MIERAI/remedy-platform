package gitops

import (
	"errors"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/i18n"
)

// helmWriter: a Helm component (chart <app>/<dir>/chart, values <app>/<dir>/values-<env>.yaml). The
// change goes into values-<env>.yaml, under the key the chart's template reads for that field. When the
// template does not read the field from values, the fix is refused: the chart is shared by every
// environment.
type helmWriter struct {
	root string
	loc  *location
	plan *plan
}

var (
	kindLine     = regexp.MustCompile(`(?m)^kind:\s*(\w+)\s*$`)
	metaNameLine = regexp.MustCompile(`(?m)^metadata:\s*\n(?:\s+.*\n)*?\s+name:\s*(\S+)`)
	metaNameFlow = regexp.MustCompile(`(?m)^metadata:\s*\{[^}]*\bname:\s*([^,}\s]+)`)
	containerRe  = regexp.MustCompile(`^(\s*)containers:\s*$`)
	itemNameRe   = regexp.MustCompile(`^(\s*)- name:\s*(\S+)`)
	valuesRef    = regexp.MustCompile(`\.Values\.([A-Za-z0-9_.]+)`)
)

// helmTemplate: one workload template of the chart.
type helmTemplate struct {
	file       string // relative
	kind, name string // name "" when templated
	lines      []string
	containers []string // literal container names ("" for a templated one)
}

func (l *location) resolveHelm(root string) error {
	dir, err := clean(path.Join(l.app.Dir, l.comp.Helm))
	if err != nil {
		return err
	}
	l.chart = path.Join(dir, "chart")
	if _, err := os.Stat(filepath.Join(root, l.chart, "Chart.yaml")); err != nil {
		return refuse("%s 不是 Helm chart(没有 Chart.yaml)", l.chart)
	}
	l.valuesFile = path.Join(dir, "values-"+l.env+".yaml")
	if _, err := os.Stat(filepath.Join(root, l.valuesFile)); errors.Is(err, os.ErrNotExist) {
		return refuse("%s 环境没有 values 文件 %s;chart 的 values.yaml 是所有环境共用的,不改它", l.env, l.valuesFile)
	} else if err != nil {
		return err
	}
	return nil
}

func (w *helmWriter) templates() ([]helmTemplate, error) {
	dir := filepath.Join(w.root, w.loc.chart, "templates")
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, refuse("%s/templates: %v", w.loc.chart, err)
	}
	var out []helmTemplate
	for _, e := range ents {
		if e.IsDir() || (!strings.HasSuffix(e.Name(), ".yaml") && !strings.HasSuffix(e.Name(), ".yml")) {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		text := string(b)
		for _, docText := range strings.Split(text, "\n---") {
			m := kindLine.FindStringSubmatch(docText)
			if m == nil {
				continue
			}
			if _, ok := workloadKinds[m[1]]; !ok {
				continue
			}
			t := helmTemplate{file: path.Join(w.loc.chart, "templates", e.Name()), kind: m[1], lines: strings.Split(docText, "\n")}
			if n := metaNameLine.FindStringSubmatch(docText); n != nil && !strings.Contains(n[1], "{{") {
				t.name = n[1]
			} else if n := metaNameFlow.FindStringSubmatch(docText); n != nil && !strings.Contains(n[1], "{{") {
				t.name = n[1]
			}
			t.containers = templateContainers(t.lines)
			out = append(out, t)
		}
	}
	return out, nil
}

// templateContainers: the `- name:` items directly under `containers:` (not initContainers).
func templateContainers(lines []string) []string {
	var out []string
	for i := 0; i < len(lines); i++ {
		m := containerRe.FindStringSubmatch(lines[i])
		if m == nil {
			continue
		}
		ind := len(m[1])
		for j := i + 1; j < len(lines); j++ {
			l := lines[j]
			if strings.TrimSpace(l) == "" || strings.HasPrefix(strings.TrimSpace(l), "#") {
				continue
			}
			lead := len(l) - len(strings.TrimLeft(l, " "))
			if lead < ind || (lead == ind && !strings.HasPrefix(strings.TrimSpace(l), "-")) {
				break
			}
			if n := itemNameRe.FindStringSubmatch(l); n != nil && len(n[1]) <= ind+2 {
				name := strings.Trim(n[2], `"'`)
				if strings.Contains(name, "{{") {
					name = ""
				}
				out = append(out, name)
			}
		}
	}
	return out
}

// valuesKey: the .Values key a template line `<field>:` reads with toYaml / directly (same or next line).
func valuesKey(lines []string, field string) []string {
	re := regexp.MustCompile(`^\s*(- )?` + regexp.QuoteMeta(field) + `:(.*)$`)
	var keys []string
	seen := map[string]bool{}
	for i, l := range lines {
		m := re.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		rest := m[2]
		if strings.TrimSpace(rest) == "" && i+1 < len(lines) {
			rest = lines[i+1]
		}
		if !strings.Contains(rest, "{{") {
			continue
		}
		if v := valuesRef.FindStringSubmatch(rest); v != nil && !seen[v[1]] {
			seen[v[1]] = true
			keys = append(keys, v[1])
		}
	}
	return keys
}

func (w *helmWriter) write() (*result, error) {
	l, p := w.loc, w.plan
	ts, err := w.templates()
	if err != nil {
		return nil, err
	}
	var pick []helmTemplate
	for _, t := range ts {
		if t.name == l.name && (l.kind == "" || l.kind == t.kind) {
			pick = append(pick, t)
		}
	}
	if len(pick) == 0 {
		var templated []helmTemplate
		for _, t := range ts {
			if t.name == "" {
				templated = append(templated, t)
			}
		}
		if len(templated) == 1 && len(ts) == 1 {
			pick = templated
		}
	}
	switch len(pick) {
	case 0:
		return nil, refuse("%s 的模板里找不到 workload %s", l.chart, l.name)
	case 1:
	default:
		return nil, ambiguous("%s 的模板里有多个 workload 叫 %s", l.chart, l.name)
	}
	t := pick[0]
	l.kind, l.template = t.kind, t.file

	if p.op == OpSetReplicas {
		if hpa, err := w.hpaTemplate(); err != nil {
			return nil, err
		} else if hpa != "" {
			return nil, refuse("chart 里有 HorizontalPodAutoscaler(%s);副本数由它管,改 HPA 的范围,不改 replicas", hpa)
		}
	}
	var field string
	switch p.op {
	case OpSetReplicas:
		field = "replicas"
	case OpSetResources:
		field = "resources"
	case OpSetProbe:
		field = p.probe
	}
	if p.op != OpSetReplicas {
		var names []string
		for _, c := range t.containers {
			if c != "" {
				names = append(names, c)
			}
		}
		switch {
		case len(t.containers) > 1: // one values key per field is only safe for a single container
			return nil, refuse("%s 有多个容器(%s),values 的键分不出是哪个容器的;需要人改", t.file, strings.Join(names, ", "))
		case len(names) == 1:
			c, err := pickContainer(p.container, l.container, names, t.file)
			if err != nil {
				return nil, err
			}
			l.container = c
		default:
			if p.container != "" {
				l.container = p.container
			}
		}
	}
	keys := valuesKey(t.lines, field)
	switch len(keys) {
	case 0:
		return nil, refuse("chart 没有把 %s 放进 values(%s 里是写死的或没有);改 chart 会影响所有环境,需要人改", field, t.file)
	case 1:
	default:
		sort.Strings(keys)
		return nil, ambiguous("%s 的 %s 读多个 values 键(%s)", t.file, field, strings.Join(keys, ", "))
	}
	prefix := strings.Split(keys[0], ".")

	// current values in this environment: chart values.yaml, then values-<env>.yaml
	var chartVals, envVals any
	if objs, err := readObjects(filepath.Join(w.root, l.chart, "values.yaml")); err == nil && len(objs) > 0 {
		chartVals = objs[0]
	}
	vd, err := loadDoc(filepath.Join(w.root, l.valuesFile))
	if err != nil {
		return nil, err
	}
	envVals = toAny(vd.root)
	effective := merge(chartVals, envVals)
	valuesPath := func(s setting) []string {
		rest := s.path[1:]
		if p.op == OpSetReplicas {
			rest = nil
		}
		return append(append([]string{}, prefix...), rest...)
	}
	// the container as the checks see it: the field's values under its Kubernetes name
	cont := map[string]any{}
	if p.op != OpSetReplicas {
		cont[field] = getAny(effective, prefix...)
		if p.op == OpSetProbe && cont[field] == nil {
			delete(cont, field)
		}
	}
	if p.scaleBy > 0 {
		if err := p.scaled(getPath(effective, prefix...)); err != nil {
			return nil, err
		}
	}
	if err := p.check(cont, l.kind+"/"+l.name+i18n.T("gx.container", l.container)+"("+l.valuesFile+")"); err != nil {
		return nil, err
	}
	if err := p.fileOK(l.valuesFile); err != nil {
		return nil, err
	}
	var changes []string
	for _, s := range p.settings {
		old := getPath(effective, valuesPath(s)...)
		if old == s.value {
			continue
		}
		changes = append(changes, changeText(s, old))
		var sg []seg
		for _, k := range valuesPath(s) {
			sg = append(sg, seg{key: k})
		}
		if _, _, err := vd.set(sg, s.value, p.note()); err != nil {
			return nil, err
		}
	}
	if len(changes) == 0 {
		return nil, refuse("%s 环境里这些值已经是要改的值;没有要改的", l.env)
	}
	if err := vd.save(); err != nil {
		return nil, err
	}
	return &result{files: []string{l.valuesFile}, where: l.valuesFile, changes: changes}, nil
}

// hpaTemplate: a chart template defining a HorizontalPodAutoscaler ("" = none).
func (w *helmWriter) hpaTemplate() (string, error) {
	dir := filepath.Join(w.root, w.loc.chart, "templates")
	ents, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return "", err
		}
		if regexp.MustCompile(`(?m)^kind:\s*HorizontalPodAutoscaler\s*$`).Match(b) {
			return path.Join(w.loc.chart, "templates", e.Name()), nil
		}
	}
	return "", nil
}
