package gitops

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/i18n"
	"gopkg.in/yaml.v3"
)

type kustomizeWriter struct {
	root string
	loc  *location
	plan *plan

	kust      *doc   // the overlay's kustomization
	kustRel   string // its path
	patchRel  string // the patch file (existing or to create)
	patchJSON bool   // a JSON 6902 patch (custom resources) instead of a strategic-merge patch
	exists    bool   // the patch file exists and is referenced
	index     int    // container index in the base (JSON patches)
}

func (w *kustomizeWriter) write() (*result, error) {
	l, p := w.loc, w.plan
	if l.kind == "Rollout" {
		if spec, _ := l.base["spec"].(map[string]any); spec["workloadRef"] != nil {
			return nil, refuse("Rollout %s 用 workloadRef 引用别的 workload;改那个 workload", l.name)
		}
	}
	w.kustRel = kustomizationFile(w.root, l.overlay)
	var err error
	if w.kust, err = loadDoc(filepath.Join(w.root, w.kustRel)); err != nil {
		return nil, err
	}
	w.patchJSON = !builtin(l.kind)

	// the container, from the base
	names, byName := containers(l.base)
	var cont map[string]any
	if p.op != OpSetReplicas {
		c, err := pickContainer(p.container, l.container, names, l.kind+"/"+l.name+"("+l.baseFile+")")
		if err != nil {
			return nil, err
		}
		l.container, cont = c, byName[c]
		for i, n := range names {
			if n == c {
				w.index = i
			}
		}
	} else if l.hpa != "" {
		return nil, refuse("%s/%s 由 HorizontalPodAutoscaler 管副本数(%s);改 HPA 的范围,不改 replicas", l.kind, l.name, l.hpa)
	}

	if err := w.findPatch(); err != nil {
		return nil, err
	}
	if p.scaleBy > 0 {
		if err := p.scaled(w.currentReplicas()); err != nil {
			return nil, err
		}
	}

	// replicas: the overlay's `replicas:` entry wins over any patch (kustomize applies it last)
	if p.op == OpSetReplicas && lookup(w.kust.root, []seg{{key: "replicas", name: l.name}}) != nil {
		s := p.settings[0]
		if err := p.fileOK(w.kustRel); err != nil {
			return nil, err
		}
		old, changed, err := w.kust.set([]seg{{key: "replicas", name: l.name}, {key: "count"}}, s.value, p.note())
		if err != nil {
			return nil, err
		}
		if !changed {
			return nil, refuse("%s 里 %s 的副本数已经是 %s;没有要改的", w.kustRel, l.name, s.value)
		}
		if err := w.kust.save(); err != nil {
			return nil, err
		}
		return &result{files: []string{w.kustRel}, where: w.kustRel, changes: []string{changeText(s, old)}}, nil
	}

	// the current values in this environment: the base, then this overlay's patch file
	spec, _ := l.base["spec"].(map[string]any)
	current := map[string]any{"replicas": spec["replicas"]}
	if cont != nil {
		current = cont
	}
	var pd *doc
	if w.exists {
		if pd, err = loadDoc(filepath.Join(w.root, w.patchRel)); err != nil {
			return nil, err
		}
		current = w.overlayed(pd, current)
	}
	if err := p.check(current, l.kind+"/"+l.name+i18n.T("gx.container", l.container)); err != nil {
		return nil, err
	}

	var changes []string
	for _, s := range p.settings {
		if s.segs != nil { // restore-config: the difference was computed against the history
			changes = append(changes, changeText(s, s.old))
			continue
		}
		if old := getPath(current, s.path...); old != s.value {
			changes = append(changes, changeText(s, old))
		}
	}
	if len(changes) == 0 {
		return nil, refuse("%s 环境里这些值已经是要改的值;没有要改的", l.env)
	}

	if err := p.fileOK(w.patchRel, w.kustRel); err != nil {
		return nil, err
	}
	if pd == nil {
		if pd, err = w.newPatch(); err != nil {
			return nil, err
		}
	}
	if w.patchJSON {
		for _, s := range p.settings {
			if s.segs != nil {
				return nil, refuse("%s/%s 用 JSON patch(自定义资源);按名字改 env 需要人改", l.kind, l.name)
			}
		}
		err = w.writeJSON(pd, current)
	} else {
		err = w.writeSMP(pd)
	}
	if err != nil {
		return nil, err
	}
	if err := pd.save(); err != nil {
		return nil, err
	}
	files := []string{w.patchRel}
	if !w.exists {
		if err := w.reference(); err != nil {
			return nil, err
		}
		if err := w.kust.save(); err != nil {
			return nil, err
		}
		files = append(files, w.kustRel)
	}
	sort.Strings(files)
	return &result{files: files, where: w.patchRel, changes: changes}, nil
}

// findPatch: the overlay's own patch file for this workload, if any. Only files inside the overlay
// directory count: a patch file elsewhere may be shared by several environments.
func (w *kustomizeWriter) findPatch() error {
	l := w.loc
	type cand struct {
		file string
		json bool
	}
	var cands []cand
	consider := func(p string, target *yaml.Node) error {
		rel, err := clean(path.Join(l.overlay, p))
		if err != nil || path.Dir(rel) != l.overlay {
			return nil
		}
		d, err := loadDoc(filepath.Join(w.root, rel))
		if err != nil {
			return fmt.Errorf("%s: %w", w.kustRel, err)
		}
		switch {
		case d.root == nil:
		case d.root.Kind == yaml.MappingNode:
			if str(d.root, "kind") == l.kind && str(get(d.root, "metadata"), "name") == l.name {
				cands = append(cands, cand{rel, false})
			}
		case d.root.Kind == yaml.SequenceNode:
			if target != nil && str(target, "kind") == l.kind && str(target, "name") == l.name {
				cands = append(cands, cand{rel, true})
			}
		}
		return nil
	}
	if v := get(w.kust.root, "patches"); v != nil && v.Kind == yaml.SequenceNode {
		for _, it := range v.Content {
			if p := str(it, "path"); p != "" {
				if err := consider(p, get(it, "target")); err != nil {
					return err
				}
			}
		}
	}
	if v := get(w.kust.root, "patchesStrategicMerge"); v != nil && v.Kind == yaml.SequenceNode {
		for _, it := range v.Content {
			if it.Kind == yaml.ScalarNode && !strings.Contains(it.Value, "\n") {
				if err := consider(it.Value, nil); err != nil {
					return err
				}
			}
		}
	}
	var usable []cand
	for _, c := range cands {
		if c.json == w.patchJSON {
			usable = append(usable, c)
		}
	}
	switch len(usable) {
	case 0:
		w.patchRel = path.Join(l.overlay, "patch-"+l.name+".yaml")
		if _, err := os.Stat(filepath.Join(w.root, w.patchRel)); err == nil {
			return refuse("%s 已经存在但 %s 没有引用它;需要人确认", w.patchRel, w.kustRel)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	case 1:
		w.patchRel, w.exists = usable[0].file, true
	default:
		var fs []string
		for _, c := range usable {
			fs = append(fs, c.file)
		}
		return ambiguous("%s 有多个 %s/%s 的补丁文件(%s),不知道该改哪个", l.overlay, l.kind, l.name, strings.Join(fs, ", "))
	}
	return nil
}

func (w *kustomizeWriter) containerSegs(s setting) []seg {
	if s.pod {
		return append(segs("spec", "template", "spec"), s.segs...)
	}
	if !s.container {
		return segs(append([]string{"spec"}, s.path...)...)
	}
	out := segs("spec", "template", "spec")
	if s.initName != "" {
		return append(append(out, seg{key: "initContainers", name: s.initName}), s.segs...)
	}
	out = append(out, seg{key: "containers", name: w.loc.container})
	if s.segs != nil {
		return append(out, s.segs...)
	}
	return append(out, segs(s.path...)...)
}

// overlayed: current values with the existing patch file applied.
func (w *kustomizeWriter) overlayed(pd *doc, current map[string]any) map[string]any {
	if pd.root == nil {
		return current
	}
	if !w.patchJSON {
		var over *yaml.Node
		if w.plan.op == OpSetReplicas {
			over = get(pd.root, "spec")
		} else {
			over = lookup(pd.root, w.containerSegs(setting{container: true}))
		}
		m, _ := merge(current, toAny(over)).(map[string]any)
		return m
	}
	prefix := w.pointerPrefix(true)
	out := any(current)
	for _, it := range pd.root.Content {
		op, ptr := str(it, "op"), str(it, "path")
		if (op != "add" && op != "replace") || !strings.HasPrefix(ptr, prefix+"/") {
			continue
		}
		out = setAny(out, toAny(get(it, "value")), strings.Split(strings.TrimPrefix(ptr, prefix+"/"), "/")...)
	}
	m, _ := out.(map[string]any)
	return m
}

// pointerPrefix: the JSON pointer of the container (or of spec, for replicas).
func (w *kustomizeWriter) pointerPrefix(container bool) string {
	if container && w.plan.op != OpSetReplicas {
		return "/spec/template/spec/containers/" + strconv.Itoa(w.index)
	}
	return "/spec"
}

func (w *kustomizeWriter) newPatch() (*doc, error) {
	l := w.loc
	abs := filepath.Join(w.root, w.patchRel)
	var text string
	if w.patchJSON {
		text = fmt.Sprintf("# %s only: JSON patch for %s/%s (base: %s). A custom resource: a strategic-merge patch would\n"+
			"# replace its whole containers list. Created by remedy-platform; edit freely.\n", l.env, l.kind, l.name, l.baseFile)
		if w.plan.op != OpSetReplicas { // guard: the index still points at the same container
			text += fmt.Sprintf("- op: test\n  path: %s/name\n  value: %s\n", w.pointerPrefix(true), l.container)
		}
	} else {
		apiVersion := l.apiVersion
		if apiVersion == "" {
			apiVersion = workloadKinds[l.kind]
		}
		text = fmt.Sprintf("# %s only: overrides for %s/%s (base: %s). Created by remedy-platform; edit freely.\n"+
			"apiVersion: %s\nkind: %s\nmetadata:\n  name: %s\n", l.env, l.kind, l.name, l.baseFile, apiVersion, l.kind, l.name)
	}
	return newDoc(abs, text)
}

func (w *kustomizeWriter) writeSMP(pd *doc) error {
	for _, s := range w.plan.settings {
		if _, _, err := pd.set(w.containerSegs(s), s.value, w.plan.note()); err != nil {
			return err
		}
	}
	return nil
}

// writeJSON: for each setting, edit the op that already sets that pointer, else append an `add` op
// (creating the missing parent objects in its value).
func (w *kustomizeWriter) writeJSON(pd *doc, current map[string]any) error {
	prefix := w.pointerPrefix(true)
	if pd.root != nil && pd.root.Kind != yaml.SequenceNode {
		return fmt.Errorf("%s: not a JSON patch list", w.patchRel)
	}
	for _, s := range w.plan.settings {
		ptr := prefix + "/" + strings.Join(s.path, "/")
		var hit *yaml.Node
		if pd.root != nil {
			for _, it := range pd.root.Content {
				if (str(it, "op") == "add" || str(it, "op") == "replace") && str(it, "path") == ptr {
					hit = it
				}
			}
		}
		if hit != nil {
			k, v := pair(hit, "value")
			if v == nil || v.Kind != yaml.ScalarNode {
				return refuse("%s: %s 的 value 不是单个值;需要人改", w.patchRel, ptr)
			}
			if v.Value != s.value {
				if err := pd.replaceScalar(k, v, s.value, w.plan.note()); err != nil {
					return err
				}
			}
			continue
		}
		// deepest existing parent in the current values
		depth := len(s.path) - 1
		for depth > 0 {
			if _, ok := getAny(current, s.path[:depth]...).(map[string]any); ok {
				break
			}
			depth--
		}
		opPath := prefix + "/" + strings.Join(s.path[:depth+1], "/")
		var value string
		if depth == len(s.path)-1 {
			value = s.value
		} else {
			n := &yaml.Node{Kind: yaml.MappingNode}
			if _, _, err := setNode(n, segs(s.path[depth+1:]...), "", s.value); err != nil {
				return err
			}
			value = flowText(n)
		}
		current, _ = setAny(current, s.value, s.path...).(map[string]any)
		dash := ""
		if pd.root != nil && len(pd.root.Content) > 0 {
			first := pd.lines[pd.root.Content[0].Line-1]
			dash = first[:len(first)-len(strings.TrimLeft(first, " "))]
		}
		if err := pd.insert(pd.lastContentLine(), dash+"- op: add", dash+"  path: "+opPath, dash+"  value: "+value+"  # "+w.plan.note()); err != nil {
			return err
		}
	}
	return nil
}

// reference adds the new patch file to the overlay's `patches:` (created at the end when absent).
func (w *kustomizeWriter) reference() error {
	l := w.loc
	file := path.Base(w.patchRel)
	item := []string{"- path: " + file + "  # " + w.plan.note()}
	if w.patchJSON {
		group, version, _ := strings.Cut(l.apiVersion, "/")
		item = append(item, fmt.Sprintf("  target: { group: %s, version: %s, kind: %s, name: %s }", group, version, l.kind, l.name))
	}
	k, v := pair(w.kust.root, "patches")
	if k == nil {
		lines := []string{"patches:"}
		for _, s := range item {
			lines = append(lines, "  "+s)
		}
		return w.kust.insert(w.kust.lastContentLine(), lines...)
	}
	if v.Kind != yaml.SequenceNode || (flow(v) && len(v.Content) > 0) {
		return refuse("%s 的 patches 不是块状列表;需要人把 %s 加进去", w.kustRel, file)
	}
	if len(v.Content) == 0 { // `patches: []`
		line := w.kust.lines[k.Line-1]
		w.kust.lines[k.Line-1] = line[:col(line, k.Column)] + "patches:"
		var lines []string
		for _, s := range item {
			lines = append(lines, strings.Repeat(" ", k.Column-1+2)+s)
		}
		return w.kust.insert(k.Line, lines...)
	}
	first := w.kust.lines[v.Content[0].Line-1]
	dash := strings.Repeat(" ", len(first)-len(strings.TrimLeft(first, " ")))
	var lines []string
	for _, s := range item {
		lines = append(lines, dash+s)
	}
	return w.kust.insert(endLine(v), lines...)
}

// currentReplicas: the replicas this environment renders today: the overlay's replicas entry, else
// its patch file, else the base ("" when none sets it).
func (w *kustomizeWriter) currentReplicas() string {
	l := w.loc
	if n := lookup(w.kust.root, []seg{{key: "replicas", name: l.name}, {key: "count"}}); n != nil && n.Kind == yaml.ScalarNode {
		return n.Value
	}
	spec, _ := l.base["spec"].(map[string]any)
	cur := map[string]any{"replicas": spec["replicas"]}
	if w.exists {
		if pd, err := loadDoc(filepath.Join(w.root, w.patchRel)); err == nil {
			cur = w.overlayed(pd, cur)
		}
	}
	return getPath(cur, "replicas")
}
