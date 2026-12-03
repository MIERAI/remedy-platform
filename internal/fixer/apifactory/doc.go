package apifactory

// Structural, minimal-diff editing of design YAML: yaml.v3 nodes locate what to change (lines), the
// change itself is a splice of text lines, so every untouched line (comments, alignment, key order)
// stays byte-identical. Same approach as api-factory's own factory/answer package.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

type doc struct {
	path  string
	lines []string // file split on "\n" (a trailing newline gives a final "")
	root  *yaml.Node
}

func loadDoc(path string) (*doc, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	d := &doc{path: path, lines: strings.Split(string(b), "\n")}
	if err := d.parse(); err != nil {
		return nil, err
	}
	return d, nil
}

func (d *doc) text() string { return strings.Join(d.lines, "\n") }

func (d *doc) parse() error {
	var n yaml.Node
	if err := yaml.Unmarshal([]byte(d.text()), &n); err != nil {
		return fmt.Errorf("%s: %w", d.path, err)
	}
	if len(n.Content) == 0 || n.Content[0].Kind != yaml.MappingNode {
		return fmt.Errorf("%s: not a YAML mapping", d.path)
	}
	d.root = n.Content[0]
	return nil
}

// save re-parses (the edit must still be valid YAML) and writes the file.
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

// replace replaces 1-based lines from..to (inclusive) with ls and re-parses.
func (d *doc) replace(from, to int, ls ...string) error {
	if from < 1 || to < from || to > len(d.lines) {
		return fmt.Errorf("replace lines %d..%d: out of range", from, to)
	}
	out := append([]string{}, d.lines[:from-1]...)
	out = append(out, ls...)
	d.lines = append(out, d.lines[to:]...)
	return d.parse()
}

// lastContentLine: the last non-blank line of the file (1-based).
func (d *doc) lastContentLine() int {
	for i := len(d.lines); i >= 1; i-- {
		if strings.TrimSpace(d.lines[i-1]) != "" {
			return i
		}
	}
	return 0
}

// get: the value of key in a mapping node (nil when absent).
func get(m *yaml.Node, key string) *yaml.Node {
	_, v := pair(m, key)
	return v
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

// endLine: the last line a node occupies.
func endLine(n *yaml.Node) int {
	if n == nil {
		return 0
	}
	end := n.Line
	if n.Kind == yaml.ScalarNode && (n.Style&yaml.LiteralStyle != 0 || n.Style&yaml.FoldedStyle != 0) {
		end = n.Line + strings.Count(strings.TrimRight(n.Value, "\n"), "\n") + 1
	}
	for _, c := range n.Content {
		if e := endLine(c); e > end {
			end = e
		}
	}
	return end
}

// indentOf: leading spaces of a 1-based line.
func (d *doc) indentOf(line int) string {
	l := d.lines[line-1]
	return l[:len(l)-len(strings.TrimLeft(l, " "))]
}

// ---- rendering values in the design-language style ----

// flowNode renders a mapping / sequence / scalar node on one line: { k: v, ... } / [a, b] / v.
func flowNode(n *yaml.Node) string {
	switch n.Kind {
	case yaml.MappingNode:
		var parts []string
		for i := 0; i+1 < len(n.Content); i += 2 {
			parts = append(parts, keyText(n.Content[i].Value)+": "+flowNode(n.Content[i+1]))
		}
		if len(parts) == 0 {
			return "{}"
		}
		return "{ " + strings.Join(parts, ", ") + " }"
	case yaml.SequenceNode:
		var parts []string
		for _, c := range n.Content {
			parts = append(parts, flowNode(c))
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case yaml.AliasNode:
		return flowNode(n.Alias)
	default:
		return scalarText(n)
	}
}

func keyText(k string) string {
	if plainOK(k) {
		return k
	}
	return quote(k)
}

func scalarText(n *yaml.Node) string {
	switch n.Tag {
	case "!!null":
		return "null"
	case "!!int", "!!float", "!!bool":
		return n.Value
	}
	if plainOK(n.Value) {
		return n.Value
	}
	return quote(n.Value)
}

// plainOK: s can be written unquoted inside a flow collection and still reads back as the same string.
func plainOK(s string) bool {
	if s == "" || strings.TrimSpace(s) != s || strings.ContainsAny(s, ":#,[]{}\"'\n\t\\`") {
		return false
	}
	if strings.ContainsRune("-?&*!|>%@", rune(s[0])) {
		return false
	}
	var n yaml.Node
	if err := yaml.Unmarshal([]byte("k: "+s), &n); err != nil || len(n.Content) == 0 {
		return false
	}
	v := get(n.Content[0], "k")
	return v != nil && v.Kind == yaml.ScalarNode && v.Tag == "!!str" && v.Value == s
}

// quote: a YAML double-quoted scalar.
func quote(s string) string {
	var b bytes.Buffer
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\t':
			b.WriteString(`\t`)
		case '\r':
			b.WriteString(`\r`)
		default:
			if r < 0x20 {
				fmt.Fprintf(&b, `\x%02x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// toNode converts a decoded JSON value (objects: keys sorted) into a yaml node. Numbers are written
// in plain decimal (no exponent), as the design language expects.
func toNode(v any) (*yaml.Node, error) {
	switch x := v.(type) {
	case nil:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null", Value: "null"}, nil
	case string:
		return strNode(x), nil
	case bool:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: strconv.FormatBool(x)}, nil
	case float64:
		tag := "!!float"
		if x == math.Trunc(x) && math.Abs(x) < 1e15 {
			tag = "!!int"
		}
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: strconv.FormatFloat(x, 'f', -1, 64)}, nil
	case int:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: strconv.Itoa(x)}, nil
	case int64:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: strconv.FormatInt(x, 10)}, nil
	case json.Number:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!float", Value: x.String()}, nil
	case []any:
		n := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		for _, e := range x {
			c, err := toNode(e)
			if err != nil {
				return nil, err
			}
			n.Content = append(n.Content, c)
		}
		return n, nil
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		n := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		for _, k := range keys {
			c, err := toNode(x[k])
			if err != nil {
				return nil, err
			}
			n.Content = append(n.Content, strNode(k), c)
		}
		return n, nil
	default:
		return nil, fmt.Errorf("unsupported value %T", v)
	}
}

// parseOrdered parses a JSON (or YAML) text into a node, keeping key order.
func parseOrdered(text string) (*yaml.Node, error) {
	var n yaml.Node
	if err := yaml.Unmarshal([]byte(text), &n); err != nil {
		return nil, err
	}
	if len(n.Content) == 0 {
		return nil, fmt.Errorf("empty document")
	}
	return n.Content[0], nil
}

// commentText: a single-line comment body (newlines folded).
func commentText(s string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(s, "\n", " ")), " ")
}
