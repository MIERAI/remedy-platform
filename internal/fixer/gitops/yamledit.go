package gitops

// Minimal, comment-preserving YAML edits (the principle of gitops-manifests' scripts/images.py and of the
// api-factory plugin): yaml.v3 nodes only locate what to change; the change is a splice of text lines, so
// every untouched line stays byte-identical. After every splice the text is re-parsed: an edit that does
// not produce valid YAML is never written.

import (
	"fmt"
	"os"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

type doc struct {
	path  string
	lines []string // the text split on "\n" (a trailing newline gives a final "")
	root  *yaml.Node
}

func newDoc(path, text string) (*doc, error) {
	d := &doc{path: path, lines: strings.Split(text, "\n")}
	return d, d.parse()
}

func loadDoc(path string) (*doc, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return newDoc(path, string(b))
}

func (d *doc) text() string { return strings.Join(d.lines, "\n") }

// parse: root is the first document's content node (nil for a file with only comments).
func (d *doc) parse() error {
	var n yaml.Node
	if err := yaml.Unmarshal([]byte(d.text()), &n); err != nil {
		return fmt.Errorf("%s: %w", d.path, err)
	}
	d.root = nil
	if len(n.Content) > 0 {
		d.root = n.Content[0]
	}
	return nil
}

func (d *doc) save() error {
	if err := d.parse(); err != nil {
		return fmt.Errorf("edited file is not valid YAML (not written): %w", err)
	}
	return os.WriteFile(d.path, []byte(d.text()), 0o644)
}

// insert puts ls after 1-based line `after` (0 = at the top) and re-parses.
func (d *doc) insert(after int, ls ...string) error {
	if after < 0 || after > len(d.lines) {
		return fmt.Errorf("insert after line %d: out of range", after)
	}
	out := append([]string{}, d.lines[:after]...)
	out = append(out, ls...)
	d.lines = append(out, d.lines[after:]...)
	return d.parse()
}

// lastContentLine: the last non-blank line (1-based; 0 = none).
func (d *doc) lastContentLine() int {
	for i := len(d.lines); i >= 1; i-- {
		if strings.TrimSpace(d.lines[i-1]) != "" {
			return i
		}
	}
	return 0
}

// pair: key and value nodes of key in mapping m.
func pair(m *yaml.Node, key string) (*yaml.Node, *yaml.Node) {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil, nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i], m.Content[i+1]
		}
	}
	return nil, nil
}

func get(m *yaml.Node, key string) *yaml.Node {
	_, v := pair(m, key)
	return v
}

func str(m *yaml.Node, key string) string {
	if v := get(m, key); v != nil && v.Kind == yaml.ScalarNode {
		return v.Value
	}
	return ""
}

// endLine: the last line a node occupies.
func endLine(n *yaml.Node) int {
	if n == nil {
		return 0
	}
	end := n.Line
	if n.Kind == yaml.ScalarNode && (n.Style&(yaml.LiteralStyle|yaml.FoldedStyle) != 0) {
		end = n.Line + strings.Count(strings.TrimRight(n.Value, "\n"), "\n") + 1
	}
	for _, c := range n.Content {
		if e := endLine(c); e > end {
			end = e
		}
	}
	return end
}

func isNull(n *yaml.Node) bool {
	return n == nil || (n.Kind == yaml.ScalarNode && (n.Tag == "!!null" || n.Value == "" && n.Style == 0))
}

func flow(n *yaml.Node) bool { return n.Style&yaml.FlowStyle != 0 }

// seg: one step of a path: a mapping key, or (name != "") a key holding a sequence of mappings and the
// item whose `name` is name (containers, kustomize replicas).
type seg struct{ key, name string }

func segs(keys ...string) []seg {
	out := make([]seg, len(keys))
	for i, k := range keys {
		out[i] = seg{key: k}
	}
	return out
}

func (s seg) String() string {
	if s.name != "" {
		return s.key + "[name=" + s.name + "]"
	}
	return s.key
}

func pathString(p []seg) string {
	var parts []string
	for _, s := range p {
		parts = append(parts, s.String())
	}
	return strings.Join(parts, ".")
}

// lookup: the node at path (nil when some step is absent).
func lookup(n *yaml.Node, path []seg) *yaml.Node {
	for _, s := range path {
		v := get(n, s.key)
		if v == nil {
			return nil
		}
		if s.name != "" {
			v = item(v, s.name)
			if v == nil {
				return nil
			}
		}
		n = v
	}
	return n
}

// item: the mapping in sequence seq whose name is name.
func item(seq *yaml.Node, name string) *yaml.Node {
	if seq == nil || seq.Kind != yaml.SequenceNode {
		return nil
	}
	for _, c := range seq.Content {
		if str(c, "name") == name {
			return c
		}
	}
	return nil
}

// set writes val (YAML scalar text) at path, creating missing keys / list items in block style. It
// returns the previous scalar value ("" when absent). note is appended as a comment on the changed line.
// An unchanged value is not touched (changed == false).
func (d *doc) set(path []seg, val, note string) (old string, changed bool, err error) {
	if d.root == nil { // empty file (only comments): append at the end
		return "", true, d.insert(d.lastContentLine(), render(path, val, note, 0)...)
	}
	if d.root.Kind != yaml.MappingNode {
		return "", false, fmt.Errorf("%s: not a YAML mapping", d.path)
	}
	m := d.root
	indent := 0
	if len(m.Content) > 0 {
		indent = m.Content[0].Column - 1
	}
	for i, s := range path {
		k, v := pair(m, s.key)
		if k == nil { // absent: insert the rest below the mapping's last line
			return "", true, d.insert(endLine(m), render(path[i:], val, note, indent)...)
		}
		if flow(m) || (v.Kind != yaml.ScalarNode && flow(v)) {
			return d.setFlow(k, v, path[i:], val, note)
		}
		last := i == len(path)-1
		if s.name != "" {
			if v.Kind != yaml.SequenceNode {
				if isNull(v) {
					return "", true, d.insert(k.Line, render(append([]seg{{name: s.name}}, path[i+1:]...), val, note, k.Column-1+2)...)
				}
				return "", false, fmt.Errorf("%s: %s is not a list", d.path, s.key)
			}
			it := item(v, s.name)
			if it == nil { // a new list item after the last one, at the items' dash column
				dash := k.Column - 1 + 2
				if len(v.Content) > 0 {
					l := d.lines[v.Content[0].Line-1]
					dash = len(l) - len(strings.TrimLeft(l, " "))
				}
				return "", true, d.insert(endLine(v), render(append([]seg{{name: s.name}}, path[i+1:]...), val, note, dash)...)
			}
			if last {
				return "", false, fmt.Errorf("%s: cannot set a list item to a scalar", d.path)
			}
			if flow(it) {
				return d.setFlowItem(it, path[i+1:], val, note)
			}
			m, indent = it, it.Content[0].Column-1
			continue
		}
		if last {
			if v.Kind != yaml.ScalarNode {
				return "", false, fmt.Errorf("%s: %s is not a single value", d.path, pathString(path))
			}
			if v.Value == val && !isNull(v) {
				return v.Value, false, nil
			}
			if isNull(v) && v.Line != k.Line {
				return "", false, fmt.Errorf("%s: line %d: unexpected layout", d.path, k.Line)
			}
			return v.Value, true, d.replaceScalar(k, v, val, note)
		}
		switch {
		case v.Kind == yaml.MappingNode:
			m, indent = v, v.Content[0].Column-1
		case isNull(v): // `resources:` with nothing below: insert the rest as its children
			return "", true, d.insert(k.Line, render(path[i+1:], val, note, k.Column-1+2)...)
		default:
			return "", false, fmt.Errorf("%s: %s is not a mapping", d.path, s.key)
		}
	}
	return "", false, fmt.Errorf("%s: empty path", d.path)
}

// render: block lines for path = val at indent. A seg with only a name starts a list item.
func render(path []seg, val, note string, indent int) []string {
	var out []string
	pad := strings.Repeat(" ", indent)
	first := ""
	for i, s := range path {
		last := i == len(path)-1
		if s.key == "" { // list item: "- name: x", then its keys two columns right of the dash
			out = append(out, pad+"- name: "+s.name)
			indent += 2
			pad = strings.Repeat(" ", indent)
			continue
		}
		line := pad + first + s.key + ":"
		if last {
			out = append(out, line+" "+val+"  # "+note)
			break
		}
		out = append(out, line)
		if s.name != "" {
			out = append(out, pad+"  - name: "+s.name)
			indent += 4
		} else {
			indent += 2
		}
		pad = strings.Repeat(" ", indent)
	}
	return out
}

// col: byte offset of 1-based rune column c in line.
func col(line string, c int) int {
	i := 0
	for n := 1; n < c && i < len(line); n++ {
		_, size := utf8.DecodeRuneInString(line[i:])
		i += size
	}
	return i
}

// replaceScalar rewrites a one-line scalar value, keeping the key, the spacing and any trailing comment.
func (d *doc) replaceScalar(k, v *yaml.Node, val, note string) error {
	if v.Style&(yaml.LiteralStyle|yaml.FoldedStyle) != 0 {
		return fmt.Errorf("%s: line %d: a block scalar; edit it by hand", d.path, v.Line)
	}
	line := d.lines[k.Line-1]
	var start, end int
	if isNull(v) && v.Line == k.Line && v.Column <= k.Column { // `key:` with no value text
		start = strings.Index(line[col(line, k.Column):], ":") + col(line, k.Column) + 1
		end = start
		val = " " + val
	} else {
		start = col(line, v.Column)
		end = scalarEnd(line, start, v)
	}
	rest := line[end:]
	if strings.Contains(rest, "#") {
		if !strings.Contains(rest, note) {
			rest = strings.TrimRight(rest, " ") + " (" + note + ")"
		}
	} else {
		rest = strings.TrimRight(rest, " ") + "  # " + note
	}
	d.lines[k.Line-1] = line[:start] + val + rest
	return d.parse()
}

// scalarEnd: byte offset just after the scalar starting at start.
func scalarEnd(line string, start int, v *yaml.Node) int {
	switch v.Style {
	case yaml.DoubleQuotedStyle:
		for i := start + 1; i < len(line); i++ {
			if line[i] == '\\' {
				i++
				continue
			}
			if line[i] == '"' {
				return i + 1
			}
		}
	case yaml.SingleQuotedStyle:
		for i := start + 1; i < len(line); i++ {
			if line[i] == '\'' {
				if i+1 < len(line) && line[i+1] == '\'' {
					i++
					continue
				}
				return i + 1
			}
		}
	}
	end := len(line)
	if i := strings.Index(line[start:], " #"); i >= 0 {
		end = start + i
	}
	return start + len(strings.TrimRight(line[start:end], " "))
}

// setFlow: the value at k (or the mapping holding it) is a one-line flow collection: rebuild that
// collection with the change and rewrite its line, keeping what comes before it and its comment.
func (d *doc) setFlow(k, v *yaml.Node, path []seg, val, note string) (string, bool, error) {
	if k.Line != endLine(v) {
		return "", false, fmt.Errorf("%s: line %d: a multi-line flow collection; edit it by hand", d.path, k.Line)
	}
	if v.Kind == yaml.ScalarNode { // the enclosing mapping is flow: the scalar sits inside it
		return "", false, fmt.Errorf("%s: line %d: a value inside a flow mapping; edit it by hand", d.path, k.Line)
	}
	cp := clone(v)
	old, changed, err := setNode(cp, path[1:], path[0].name, val)
	if err != nil || !changed {
		return old, changed, err
	}
	return old, true, d.rewriteFlow(v, cp, note)
}

// setFlowItem: a list item written as a flow mapping ({ name: x, ... }).
func (d *doc) setFlowItem(it *yaml.Node, path []seg, val, note string) (string, bool, error) {
	if it.Line != endLine(it) {
		return "", false, fmt.Errorf("%s: line %d: a multi-line flow collection; edit it by hand", d.path, it.Line)
	}
	cp := clone(it)
	old, changed, err := setNode(cp, path, "", val)
	if err != nil || !changed {
		return old, changed, err
	}
	return old, true, d.rewriteFlow(it, cp, note)
}

func (d *doc) rewriteFlow(orig, repl *yaml.Node, note string) error {
	line := d.lines[orig.Line-1]
	start := col(line, orig.Column)
	end, err := flowEnd(line, start)
	if err != nil {
		return fmt.Errorf("%s: line %d: %v", d.path, orig.Line, err)
	}
	rest := line[end:]
	if strings.Contains(rest, "#") {
		if !strings.Contains(rest, note) {
			rest = strings.TrimRight(rest, " ") + " (" + note + ")"
		}
	} else {
		rest = strings.TrimRight(rest, " ") + "  # " + note
	}
	d.lines[orig.Line-1] = line[:start] + flowText(repl) + rest
	return d.parse()
}

// flowEnd: byte offset after the bracketed collection starting at start.
func flowEnd(line string, start int) (int, error) {
	depth := 0
	var quote byte
	for i := start; i < len(line); i++ {
		c := line[i]
		switch {
		case quote != 0:
			if c == '\\' && quote == '"' {
				i++
			} else if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
		case c == '{' || c == '[':
			depth++
		case c == '}' || c == ']':
			depth--
			if depth == 0 {
				return i + 1, nil
			}
		}
	}
	return 0, fmt.Errorf("unbalanced flow collection")
}

// setNode: path = val inside an in-memory node tree (a flow collection being rebuilt). itemName: when
// n is a sequence, the item to descend into (created if absent).
func setNode(n *yaml.Node, path []seg, itemName, val string) (string, bool, error) {
	if itemName != "" {
		if n.Kind != yaml.SequenceNode {
			return "", false, fmt.Errorf("not a list")
		}
		it := item(n, itemName)
		if it == nil {
			it = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: []*yaml.Node{scalar("name"), scalar(itemName)}}
			n.Content = append(n.Content, it)
		}
		n = it
	}
	for i, s := range path {
		if n.Kind != yaml.MappingNode {
			return "", false, fmt.Errorf("%s: not a mapping", s.key)
		}
		_, v := pair(n, s.key)
		last := i == len(path)-1
		if v == nil {
			if last {
				n.Content = append(n.Content, scalar(s.key), scalar(val))
				return "", true, nil
			}
			v = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			if s.name != "" {
				v = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
			}
			n.Content = append(n.Content, scalar(s.key), v)
		}
		if last {
			if v.Kind != yaml.ScalarNode {
				return "", false, fmt.Errorf("%s: not a single value", s.key)
			}
			if v.Value == val {
				return val, false, nil
			}
			old := v.Value
			*v = *scalar(val)
			return old, true, nil
		}
		if s.name != "" {
			return setNode(v, path[i+1:], s.name, val)
		}
		n = v
	}
	return "", false, fmt.Errorf("empty path")
}

func scalar(s string) *yaml.Node { return &yaml.Node{Kind: yaml.ScalarNode, Value: s} }

func clone(n *yaml.Node) *yaml.Node {
	c := *n
	c.Content = nil
	for _, x := range n.Content {
		c.Content = append(c.Content, clone(x))
	}
	return &c
}

// flowText renders a node on one line in the style of the manifests: { k: v, ... } / [a, b].
func flowText(n *yaml.Node) string {
	switch n.Kind {
	case yaml.MappingNode:
		var parts []string
		for i := 0; i+1 < len(n.Content); i += 2 {
			parts = append(parts, n.Content[i].Value+": "+flowText(n.Content[i+1]))
		}
		if len(parts) == 0 {
			return "{}"
		}
		return "{ " + strings.Join(parts, ", ") + " }"
	case yaml.SequenceNode:
		var parts []string
		for _, c := range n.Content {
			parts = append(parts, flowText(c))
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case yaml.AliasNode:
		return flowText(n.Alias)
	}
	switch n.Style {
	case yaml.DoubleQuotedStyle:
		return fmt.Sprintf("%q", n.Value)
	case yaml.SingleQuotedStyle:
		return "'" + strings.ReplaceAll(n.Value, "'", "''") + "'"
	}
	return n.Value
}

// toAny decodes a node into plain Go values (maps, slices, strings for scalars).
func toAny(n *yaml.Node) any {
	if n == nil {
		return nil
	}
	switch n.Kind {
	case yaml.DocumentNode:
		if len(n.Content) > 0 {
			return toAny(n.Content[0])
		}
		return nil
	case yaml.MappingNode:
		m := map[string]any{}
		for i := 0; i+1 < len(n.Content); i += 2 {
			m[n.Content[i].Value] = toAny(n.Content[i+1])
		}
		return m
	case yaml.SequenceNode:
		var s []any
		for _, c := range n.Content {
			s = append(s, toAny(c))
		}
		return s
	case yaml.AliasNode:
		return toAny(n.Alias)
	}
	if n.Tag == "!!null" {
		return nil
	}
	return n.Value
}
