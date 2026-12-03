package apifactory

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// hotAnswers: the values 同时抢 accepts (api-factory factory/design/hot.go).
var hotAnswers = map[string]bool{"是": true, "否": true, "不确定": true}

// set: a top-level key of the API design (同时抢, or 负载 with a mapping value).
func (e *editor) set() (string, string, error) {
	abs, rel, err := e.apiFile()
	if err != nil {
		return "", "", err
	}
	d, err := loadDoc(abs)
	if err != nil {
		return "", "", err
	}
	switch e.change.Path {
	case "同时抢":
		val, ok := e.change.Value.(string)
		if !ok || !hotAnswers[val] {
			return "", "", fmt.Errorf("同时抢 只能是 是 / 否 / 不确定 (got %v)", e.change.Value)
		}
		if err := e.setScalar(d, "同时抢", val); err != nil {
			return "", "", err
		}
		if err := d.save(); err != nil {
			return "", "", err
		}
		return rel, fmt.Sprintf("%s 的设计书: 同时抢 改成 %s", apiName(d), val), nil
	case "负载":
		m, ok := e.change.Value.(map[string]any)
		if !ok {
			return "", "", fmt.Errorf("负载 的值要是 { QPS: n, p99: nms, ... }")
		}
		fields := map[string]string{}
		for k, v := range m {
			switch x := v.(type) {
			case string:
				fields[k] = x
			case float64:
				fields[k] = trimFloat(x)
			default:
				fields[k] = fmt.Sprint(x)
			}
		}
		if err := e.writeLoad(d, fields); err != nil {
			return "", "", err
		}
		if err := d.save(); err != nil {
			return "", "", err
		}
		return rel, fmt.Sprintf("%s 的设计书: 写明 负载", apiName(d)), nil
	default:
		return "", "", fmt.Errorf("set: only 同时抢 / 负载 can be set (got %q)", e.change.Path)
	}
}

// setLoad: Fields {qps, p99_seconds} → 负载: { QPS: <n>, p99: <n>ms } (docs/design/hotspots.md §3).
func (e *editor) setLoad() (string, string, error) {
	abs, rel, err := e.apiFile()
	if err != nil {
		return "", "", err
	}
	d, err := loadDoc(abs)
	if err != nil {
		return "", "", err
	}
	fields := map[string]string{}
	var parts []string
	if q, ok := fieldNumber(e.change.Fields, "qps"); ok {
		if q <= 0 || math.IsNaN(q) || math.IsInf(q, 0) {
			return "", "", fmt.Errorf("qps must be > 0 (got %v)", q)
		}
		fields["QPS"] = strconv.Itoa(int(math.Ceil(q)))
		parts = append(parts, "QPS "+fields["QPS"])
	}
	if p, ok := fieldNumber(e.change.Fields, "p99_seconds"); ok {
		ms := int(math.Round(p * 1000))
		if ms < 1 || math.IsNaN(p) {
			return "", "", fmt.Errorf("p99_seconds must be >= 0.001 (got %v)", p)
		}
		fields["p99"] = strconv.Itoa(ms) + "ms"
		parts = append(parts, "p99 "+fields["p99"])
	}
	if len(fields) == 0 {
		return "", "", fmt.Errorf("set-load needs fields qps and/or p99_seconds")
	}
	if err := e.writeLoad(d, fields); err != nil {
		return "", "", err
	}
	if err := d.save(); err != nil {
		return "", "", err
	}
	return rel, fmt.Sprintf("%s 的设计书: 写明 负载(%s)", apiName(d), strings.Join(parts, ", ")), nil
}

var loadKeys = []string{"QPS", "p99", "键分布", "桶数"}

// writeLoad merges fields into 负载 (keeping keys already there) and writes it as one flow line.
func (e *editor) writeLoad(d *doc, fields map[string]string) error {
	for k := range fields {
		if !slices.Contains(loadKeys, k) {
			return fmt.Errorf("负载 只能写 %s (got %q)", strings.Join(loadKeys, " / "), k)
		}
	}
	if q, ok := fields["QPS"]; ok {
		if n, err := strconv.Atoi(q); err != nil || n <= 0 {
			return fmt.Errorf("负载.QPS 必须是正整数 (got %q)", q)
		}
	}
	if p, ok := fields["p99"]; ok {
		n, err := strconv.Atoi(strings.TrimSuffix(p, "ms"))
		if !strings.HasSuffix(p, "ms") || err != nil || n <= 0 || strings.HasPrefix(p, "0") {
			return fmt.Errorf("负载.p99 要写成 <正整数>ms (got %q)", p)
		}
	}
	k, v := pair(d.root, "负载")
	type kv struct{ k, v string }
	var items []kv
	if v != nil {
		if v.Kind != yaml.MappingNode {
			return fmt.Errorf("负载 is not a mapping; edit it by hand")
		}
		for i := 0; i+1 < len(v.Content); i += 2 {
			items = append(items, kv{v.Content[i].Value, flowNode(v.Content[i+1])})
		}
	}
	changed := false
	for _, key := range loadKeys { // new keys in the documented order
		val, ok := fields[key]
		if !ok {
			continue
		}
		found := false
		for i := range items {
			if items[i].k == key {
				found = true
				if items[i].v != val {
					items[i].v, changed = val, true
				}
			}
		}
		if !found {
			items = append(items, kv{key, val})
			changed = true
		}
	}
	if !changed {
		return fmt.Errorf("负载 already says that; nothing to change")
	}
	var parts []string
	for _, it := range items {
		parts = append(parts, it.k+": "+it.v)
	}
	line := "负载: { " + strings.Join(parts, ", ") + " }"
	if k == nil {
		return d.insert(e.anchorAfterKind(d, "同时抢"), line+"  # "+e.remedyNote())
	}
	comment := lineComment(k, v)
	line += "  " + e.withNote(comment)
	return d.replace(k.Line, endLine(v), line)
}

// anchorAfterKind: the line after which a new top-level key goes: after `prefer` if present, else after 种类.
func (e *editor) anchorAfterKind(d *doc, prefer string) int {
	if _, v := pair(d.root, prefer); v != nil {
		return endLine(v)
	}
	if _, v := pair(d.root, "种类"); v != nil {
		return endLine(v)
	}
	if _, v := pair(d.root, "风险"); v != nil {
		return endLine(v)
	}
	return d.lastContentLine()
}

func lineComment(k, v *yaml.Node) string {
	if k != nil && k.LineComment != "" {
		return k.LineComment
	}
	if v != nil && v.Kind == yaml.ScalarNode {
		return v.LineComment
	}
	if v != nil && v.Style&yaml.FlowStyle != 0 {
		return v.LineComment
	}
	return ""
}

// withNote: an existing trailing comment plus the remedy note, or just the note.
func (e *editor) withNote(comment string) string {
	if comment == "" {
		return "# " + e.remedyNote()
	}
	if strings.Contains(comment, e.remedyNote()) {
		return comment
	}
	return comment + " (" + e.remedyNote() + ")"
}

// setScalar sets a top-level single-line scalar key, keeping its trailing comment (and its column).
func (e *editor) setScalar(d *doc, key, val string) error {
	k, v := pair(d.root, key)
	if k == nil {
		return d.insert(e.anchorAfterKind(d, ""), key+": "+val+"  # "+e.remedyNote())
	}
	if v.Kind != yaml.ScalarNode || v.Line != k.Line || v.Style&(yaml.LiteralStyle|yaml.FoldedStyle) != 0 {
		return fmt.Errorf("%s is not a one-line value; edit it by hand", key)
	}
	if v.Value == val {
		return fmt.Errorf("%s is already %s; nothing to change", key, val)
	}
	line := d.lines[k.Line-1]
	at := strings.Index(line, key+":")
	if at < 0 {
		return fmt.Errorf("line %d: cannot find key %q", k.Line, key+":")
	}
	head := line[:at+len(key)+1]
	rest := line[len(head):]
	comment := lineComment(k, v)
	if comment == "" {
		d.lines[k.Line-1] = head + " " + val + "  # " + e.remedyNote()
		return d.parse()
	}
	ci := strings.LastIndex(rest, comment)
	if ci < 0 {
		return fmt.Errorf("line %d: cannot find the comment", k.Line)
	}
	pad := width(rest[:ci]) - width(" "+val) // keep the comment's column when possible
	if pad < 1 {
		pad = 1
	}
	d.lines[k.Line-1] = head + " " + val + strings.Repeat(" ", pad) + e.withNote(comment)
	return d.parse()
}

// width: display width (East Asian wide characters count 2).
func width(s string) int {
	n := 0
	for _, r := range s {
		if r >= 0x1100 && (r <= 0x115f || (r >= 0x2e80 && r <= 0xa4cf) || (r >= 0xac00 && r <= 0xd7a3) ||
			(r >= 0xf900 && r <= 0xfaff) || (r >= 0xfe30 && r <= 0xfe4f) || (r >= 0xff00 && r <= 0xff60) ||
			(r >= 0xffe0 && r <= 0xffe6) || r >= 0x20000) {
			n += 2
		} else {
			n++
		}
	}
	return n
}
