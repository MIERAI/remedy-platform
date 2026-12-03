// Package sloplatform: the fixer plugin for SLO definitions of an slo-platform instance (an app.yaml's
// `slos:` list, slo-platform docs/app-yaml.md). It lands the definition side of an SLI gap (internal/obsgap,
// design §6.11):
//
//	retire-slo            remove SLOs (Fields slos) — also from capacity.slos, which names SLOs
//	set-slo-environments  keep SLOs only in some environments (Fields slos, environments)
//	set-slo-matcher       one label value of one SLO's matchers (Fields slo, label, from, to)
//
// Same principle as the gitops plugin: yaml.v3 only locates, the edit is line-based, every untouched line
// stays byte-identical (comments included); the result must parse and say what was asked.
package sloplatform

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// Ops.
const (
	OpRetireSLO       = "retire-slo"
	OpSetEnvironments = "set-slo-environments"
	OpSetMatcher      = "set-slo-matcher"
)

// ProposalField: the Fields key carrying the proposal id (propose.ProposalField).
const ProposalField = "remedy_proposal"

// Ops: capabilities.
func Ops() []string { return []string{OpRetireSLO, OpSetEnvironments, OpSetMatcher} }

// Handle answers one plugin/v1 request.
func Handle(req contract.PluginRequest) contract.PluginResponse {
	fail := func(err error) contract.PluginResponse {
		return contract.PluginResponse{Schema: contract.SchemaPlugin, Error: err.Error()}
	}
	if req.Schema != contract.SchemaPlugin {
		return fail(fmt.Errorf("schema %q, want %s", req.Schema, contract.SchemaPlugin))
	}
	switch req.Op {
	case "capabilities":
		return contract.PluginResponse{Schema: contract.SchemaPlugin, OK: true, Ops: Ops()}
	case "apply":
		if req.Change == nil || req.Workdir == "" {
			return fail(fmt.Errorf("apply needs workdir and change"))
		}
		files, summary, err := Apply(req.Workdir, *req.Change)
		if err != nil {
			return fail(err)
		}
		return contract.PluginResponse{Schema: contract.SchemaPlugin, OK: true, FilesChanged: files, Summary: summary}
	}
	return fail(fmt.Errorf("unknown op %q (capabilities | apply)", req.Op))
}

var (
	nameRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	labelRe = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
)

func strs(v any) ([]string, error) {
	switch x := v.(type) {
	case []string:
		return x, nil
	case []any:
		out := make([]string, 0, len(x))
		for _, e := range x {
			s, ok := e.(string)
			if !ok {
				return nil, fmt.Errorf("list item %v is not a string", e)
			}
			out = append(out, s)
		}
		return out, nil
	}
	return nil, fmt.Errorf("want a list of strings, got %T", v)
}

func str(f map[string]any, k string) string {
	s, _ := f[k].(string)
	return s
}

// Apply lands the change in workdir.
func Apply(workdir string, c contract.FixSpec) ([]string, string, error) {
	if c.File == "" || filepath.IsAbs(c.File) || strings.Contains(c.File, "..") || filepath.Base(c.File) != "app.yaml" {
		return nil, "", fmt.Errorf("file must be a relative <app>/app.yaml, got %q", c.File)
	}
	path := filepath.Join(workdir, c.File)
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, "", err
	}
	f, err := parseFile(b)
	if err != nil {
		return nil, "", fmt.Errorf("%s: %w", c.File, err)
	}
	note := "remedy"
	if id := strings.Join(strings.Fields(str(c.Fields, ProposalField)), " "); id != "" {
		note = "remedy: " + id
	}
	var summary string
	switch c.Op {
	case OpRetireSLO:
		names, err := strs(c.Fields["slos"])
		if err != nil || len(names) == 0 {
			return nil, "", fmt.Errorf("retire-slo needs slos: %v", err)
		}
		if err := f.retire(names); err != nil {
			return nil, "", err
		}
		summary = fmt.Sprintf("退役 SLO %s（没有流量 / 不再需要；连同 capacity.slos 里的引用）", strings.Join(names, ", "))
	case OpSetEnvironments:
		names, err := strs(c.Fields["slos"])
		if err != nil || len(names) == 0 {
			return nil, "", fmt.Errorf("set-slo-environments needs slos: %v", err)
		}
		envs, err := strs(c.Fields["environments"])
		if err != nil || len(envs) == 0 {
			return nil, "", fmt.Errorf("set-slo-environments needs environments: %v", err)
		}
		if err := f.setEnvs(names, envs, note); err != nil {
			return nil, "", err
		}
		summary = fmt.Sprintf("SLO %s 只保留在环境 %s", strings.Join(names, ", "), strings.Join(envs, ", "))
	case OpSetMatcher:
		slo, label, from, to := str(c.Fields, "slo"), str(c.Fields, "label"), str(c.Fields, "from"), str(c.Fields, "to")
		if err := f.setMatcher(slo, label, from, to, note); err != nil {
			return nil, "", err
		}
		summary = fmt.Sprintf("SLO %s 的 %s=%q 改为 %q", slo, label, from, to)
	default:
		return nil, "", fmt.Errorf("unknown change op %q (%s)", c.Op, strings.Join(Ops(), " | "))
	}
	out := f.text()
	if out == string(b) {
		return nil, "", fmt.Errorf("没有要改的（%s 已经是要求的样子）", c.File)
	}
	if err := check(out, c); err != nil {
		return nil, "", fmt.Errorf("修改后的 %s 不对，不写：%w", c.File, err)
	}
	if err := os.WriteFile(path, []byte(out), 0o644); err != nil {
		return nil, "", err
	}
	return []string{c.File}, summary, nil
}

// file: the lines plus the located nodes.
type file struct {
	lines    []string // without "\n"
	trailing bool     // the file ended with a newline
	slos     *yaml.Node
	capSLOs  *yaml.Node
	items    map[string]*yaml.Node // slo name → its mapping node
	order    []string
}

func parseFile(b []byte) (*file, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return nil, err
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("not a mapping")
	}
	s := string(b)
	f := &file{trailing: strings.HasSuffix(s, "\n"), items: map[string]*yaml.Node{}}
	f.lines = strings.Split(strings.TrimSuffix(s, "\n"), "\n")
	root := doc.Content[0]
	f.slos = mapGet(root, "slos")
	if f.slos == nil || f.slos.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("no slos: list")
	}
	if f.slos.Style&yaml.FlowStyle != 0 {
		return nil, fmt.Errorf("slos: is a flow list; only block lists are edited")
	}
	for _, it := range f.slos.Content {
		n := mapGet(it, "name")
		if it.Kind != yaml.MappingNode || n == nil {
			return nil, fmt.Errorf("an slos item without a name (line %d)", it.Line)
		}
		if _, dup := f.items[n.Value]; dup {
			return nil, fmt.Errorf("slo %s twice", n.Value)
		}
		f.items[n.Value] = it
		f.order = append(f.order, n.Value)
	}
	if c := mapGet(root, "capacity"); c != nil {
		f.capSLOs = mapGet(c, "slos")
	}
	return f, nil
}

func mapGet(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func (f *file) text() string {
	s := strings.Join(f.lines, "\n")
	if f.trailing {
		s += "\n"
	}
	return s
}

func indent(l string) int { return len(l) - len(strings.TrimLeft(l, " ")) }

func blankOrComment(l string) bool {
	t := strings.TrimSpace(l)
	return t == "" || strings.HasPrefix(t, "#")
}

// span: the 0-based line range [start, end) of an slos item. Comment / blank lines right before the next
// item (or after the last one) belong to what follows, not to this item.
func (f *file) span(name string) (int, int) {
	it := f.items[name]
	start := it.Line - 1
	dash := it.Column - 3 // "- " before the first key
	end := len(f.lines)
	i := slices.Index(f.order, name)
	if i+1 < len(f.order) {
		end = f.items[f.order[i+1]].Line - 1
	} else {
		for k := start + 1; k < len(f.lines); k++ {
			if !blankOrComment(f.lines[k]) && indent(f.lines[k]) <= dash {
				end = k
				break
			}
		}
	}
	for end > start+1 && blankOrComment(f.lines[end-1]) {
		end--
	}
	return start, end
}

func (f *file) need(names []string) error {
	for _, n := range names {
		if !nameRe.MatchString(n) {
			return fmt.Errorf("bad slo name %q", n)
		}
		if _, ok := f.items[n]; !ok {
			return fmt.Errorf("没有叫 %s 的 SLO", n)
		}
	}
	return nil
}

func (f *file) retire(names []string) error {
	if err := f.need(names); err != nil {
		return err
	}
	if len(names) == len(f.order) {
		return fmt.Errorf("不能退役全部 SLO（这个应用就没有 SLO 了）；请人决定")
	}
	type rng struct{ s, e int }
	var rs []rng
	for _, n := range names {
		s, e := f.span(n)
		rs = append(rs, rng{s, e})
	}
	if f.capSLOs != nil { // before removing lines: its line number moves
		if err := f.dropFromCapacity(names); err != nil {
			return err
		}
	}
	slices.SortFunc(rs, func(a, b rng) int { return b.s - a.s })
	for _, r := range rs {
		f.lines = append(f.lines[:r.s], f.lines[r.e:]...)
	}
	return nil
}

func (f *file) dropFromCapacity(names []string) error {
	n := f.capSLOs
	if n.Kind != yaml.SequenceNode {
		return nil
	}
	hit := false
	for _, it := range n.Content {
		if slices.Contains(names, it.Value) {
			hit = true
		}
	}
	if !hit {
		return nil
	}
	if n.Style&yaml.FlowStyle == 0 {
		var del []int
		for _, it := range n.Content {
			if slices.Contains(names, it.Value) {
				del = append(del, it.Line-1)
			}
		}
		slices.Sort(del)
		for i := len(del) - 1; i >= 0; i-- {
			f.lines = append(f.lines[:del[i]], f.lines[del[i]+1:]...)
		}
		return nil
	}
	ln := n.Line - 1
	l := f.lines[ln]
	open := n.Column - 1
	closeAt := strings.IndexByte(l[open:], ']')
	if open >= len(l) || l[open] != '[' || closeAt < 0 {
		return fmt.Errorf("capacity.slos: a flow list over several lines is not edited")
	}
	var keep []string
	for _, it := range n.Content {
		if !slices.Contains(names, it.Value) {
			keep = append(keep, it.Value)
		}
	}
	if len(keep) == 0 {
		return fmt.Errorf("capacity.slos 只剩下要退役的 SLO；容量测试要换 SLO，请人决定")
	}
	f.lines[ln] = l[:open] + "[" + strings.Join(keep, ", ") + "]" + l[open+closeAt+1:]
	return nil
}

func (f *file) setEnvs(names, envs []string, note string) error {
	if err := f.need(names); err != nil {
		return err
	}
	for _, e := range envs {
		if !nameRe.MatchString(e) {
			return fmt.Errorf("bad environment name %q", e)
		}
	}
	val := "[" + strings.Join(envs, ", ") + "]"
	// bottom-up so line numbers stay valid
	order := slices.Clone(names)
	slices.SortFunc(order, func(a, b string) int { return f.items[b].Line - f.items[a].Line })
	for _, n := range order {
		it := f.items[n]
		if it.Style&yaml.FlowStyle != 0 {
			return fmt.Errorf("slo %s is a flow mapping; not edited", n)
		}
		if cur := mapGet(it, "environments"); cur != nil {
			if cur.Kind != yaml.SequenceNode || cur.Style&yaml.FlowStyle == 0 {
				return fmt.Errorf("slo %s: environments is not a one-line [..] list; not edited", n)
			}
			ln := cur.Line - 1
			l := f.lines[ln]
			o := cur.Column - 1
			c := strings.IndexByte(l[o:], ']')
			if c < 0 {
				return fmt.Errorf("slo %s: environments spans lines; not edited", n)
			}
			f.lines[ln] = l[:o] + val + l[o+c+1:] + "   # " + note
			continue
		}
		name := mapGet(it, "name")
		pad := strings.Repeat(" ", it.Column-1)
		line := pad + "environments: " + val + "   # " + note
		at := name.Line // after the name line (0-based insert index)
		f.lines = append(f.lines[:at], append([]string{line}, f.lines[at:]...)...)
	}
	return nil
}

func (f *file) setMatcher(slo, label, from, to, note string) error {
	if err := f.need([]string{slo}); err != nil {
		return err
	}
	if !labelRe.MatchString(label) {
		return fmt.Errorf("bad label %q", label)
	}
	for _, v := range []string{from, to} {
		if v == "" || strings.ContainsAny(v, "\"'\\\n#") {
			return fmt.Errorf("label value %q: empty or has quotes / backslash / # (not edited)", v)
		}
	}
	s, e := f.span(slo)
	old := label + `="` + from + `"`
	hits := 0
	at := -1
	for k := s; k < e; k++ {
		if c := strings.Count(f.lines[k], old); c > 0 {
			hits += c
			at = k
		}
	}
	if hits != 1 {
		return fmt.Errorf("slo %s: %s 出现 %d 次（要正好 1 次）", slo, old, hits)
	}
	f.lines[at] = strings.Replace(f.lines[at], old, label+`="`+to+`"`, 1) + "   # " + note
	return nil
}

// check: the result parses and says what was asked.
func check(out string, c contract.FixSpec) error {
	f, err := parseFile([]byte(out))
	if err != nil {
		return err
	}
	switch c.Op {
	case OpRetireSLO:
		names, _ := strs(c.Fields["slos"])
		for _, n := range names {
			if _, ok := f.items[n]; ok {
				return fmt.Errorf("slo %s still there", n)
			}
			if f.capSLOs != nil {
				for _, it := range f.capSLOs.Content {
					if it.Value == n {
						return fmt.Errorf("capacity.slos still names %s", n)
					}
				}
			}
		}
	case OpSetEnvironments:
		names, _ := strs(c.Fields["slos"])
		envs, _ := strs(c.Fields["environments"])
		for _, n := range names {
			var got []string
			if e := mapGet(f.items[n], "environments"); e != nil {
				for _, x := range e.Content {
					got = append(got, x.Value)
				}
			}
			if !slices.Equal(got, envs) {
				return fmt.Errorf("slo %s environments %v, want %v", n, got, envs)
			}
		}
	case OpSetMatcher:
		it := f.items[str(c.Fields, "slo")]
		found := false
		for _, k := range []string{"availability", "latency", "age", "bool"} {
			if m := mapGet(mapGet(it, k), "matchers"); m != nil && strings.Contains(m.Value, str(c.Fields, "label")+`="`+str(c.Fields, "to")+`"`) {
				found = true
			}
		}
		if !found {
			return fmt.Errorf("matchers do not have the new value")
		}
	}
	return nil
}
