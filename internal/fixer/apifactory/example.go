package apifactory

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// CaptureSchema: the error-capture record written by api-factory (capture workstream).
const CaptureSchema = "factory.capture/v1"

// example: one example to append, independent of where it came from.
type example struct {
	desc     string
	now      string     // capture's request start time (design-language 现在, domain time zone)
	input    *yaml.Node // mapping (ordered)
	tables   []string   // table order
	rows     map[string][]*yaml.Node
	capture  bool
	comments []string // shown above the entry: the actual (wrong) output etc.
}

func strNode(s string) *yaml.Node { return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: s} }

// parseCapture reads a factory.capture/v1 record (key order kept).
func parseCapture(raw any) (*example, error) {
	var text string
	switch v := raw.(type) {
	case string:
		text = v
	case map[string]any:
		b, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		text = string(b)
	default:
		return nil, fmt.Errorf("capture must be a JSON string")
	}
	n, err := parseOrdered(text)
	if err != nil || n.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("capture is not a JSON object: %v", err)
	}
	s := func(k string) string {
		if v := get(n, k); v != nil && v.Kind == yaml.ScalarNode && v.Tag != "!!null" {
			return v.Value
		}
		return ""
	}
	if s("schema") != CaptureSchema {
		return nil, fmt.Errorf("capture schema %q, want %s", s("schema"), CaptureSchema)
	}
	ex := &example{now: s("now"), capture: true, rows: map[string][]*yaml.Node{}}
	ex.input = get(n, "request")
	if ex.input == nil || ex.input.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("capture has no request object")
	}
	if rows := get(n, "rows"); rows != nil && rows.Tag != "!!null" {
		if rows.Kind != yaml.MappingNode {
			return nil, fmt.Errorf("capture rows must be an object of tables")
		}
		for i := 0; i+1 < len(rows.Content); i += 2 {
			t, list := rows.Content[i].Value, rows.Content[i+1]
			if list.Kind != yaml.SequenceNode {
				return nil, fmt.Errorf("capture rows.%s must be a list", t)
			}
			ex.tables = append(ex.tables, t)
			ex.rows[t] = list.Content
		}
	}
	strs := func(k string) []string {
		var out []string
		if v := get(n, k); v != nil && v.Kind == yaml.SequenceNode {
			for _, c := range v.Content {
				out = append(out, c.Value)
			}
		}
		return out
	}
	violations, masked := strs("violations"), strs("masked")
	ex.desc = fmt.Sprintf("线上记录(%s,%s)", s("reason"), s("at"))
	if len(violations) > 0 {
		ex.desc += ": " + strings.Join(violations, "; ")
	}
	if out := get(n, "output"); out != nil && out.Tag != "!!null" {
		ex.comments = append(ex.comments, "实际输出(错误): "+flowNode(out))
	}
	if e := s("error"); e != "" {
		ex.comments = append(ex.comments, "实际: 错误 "+commentText(e))
	}
	if len(violations) > 0 {
		ex.comments = append(ex.comments, "违反: "+strings.Join(violations, "; "))
	}
	if len(masked) > 0 {
		ex.comments = append(ex.comments, "脱敏的列(假值,不是真实数据): "+strings.Join(masked, ", "))
	}
	if r := s("rpc"); r != "" {
		ex.comments = append(ex.comments, "RPC: "+r+",请求开始的时刻(现在): "+ex.now)
	}
	return ex, nil
}

// explicitExample reads Fields {说明, 输入, 准备数据, 实际输出}.
func explicitExample(f map[string]any) (*example, error) {
	ex := &example{desc: fieldString(f, "说明"), rows: map[string][]*yaml.Node{}, now: fieldString(f, "现在")}
	if ex.desc == "" {
		return nil, fmt.Errorf("append-example needs 说明 (or capture)")
	}
	in, ok := f["输入"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("append-example needs 输入 as an object")
	}
	var err error
	if ex.input, err = toNode(in); err != nil {
		return nil, err
	}
	if p, ok := f["准备数据"]; ok && p != nil {
		tables, ok := p.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("准备数据 must be an object of tables")
		}
		for t := range tables {
			ex.tables = append(ex.tables, t)
		}
		sort.Strings(ex.tables)
		for _, t := range ex.tables {
			list, ok := tables[t].([]any)
			if !ok {
				return nil, fmt.Errorf("准备数据.%s must be a list of rows", t)
			}
			for _, r := range list {
				n, err := toNode(r)
				if err != nil {
					return nil, err
				}
				if n.Kind != yaml.MappingNode {
					return nil, fmt.Errorf("准备数据.%s: a row must be an object", t)
				}
				ex.rows[t] = append(ex.rows[t], n)
			}
		}
	}
	if out, ok := f["实际输出"]; ok {
		n, err := toNode(out)
		if err != nil {
			return nil, err
		}
		ex.comments = append(ex.comments, "实际输出(错误): "+flowNode(n))
	}
	return ex, nil
}

var commandKinds = map[string]bool{"组合命令": true, "新建": true, "按键更新": true, "按键删除": true}

// appendExample adds an example whose 结果 is `待确认` (a human fills the correct value).
//
//   - A capture of a 计算 API whose rows come from its 数据来源 becomes a 计算例子 entry
//     (输入 + 输入行 = exactly what the pure function saw; it does not disturb the shared 准备数据,
//     which every other 用例 starts from).
//   - Everything else becomes a 例子.用例 entry; the rows are appended to 例子.准备数据 and 现在 is
//     written on the case only when the API uses 现在 (the factory rejects 现在 otherwise).
func (e *editor) appendExample() (string, string, error) {
	var ex *example
	var err error
	if c, ok := e.change.Fields["capture"]; ok {
		ex, err = parseCapture(c)
	} else {
		ex, err = explicitExample(e.change.Fields)
	}
	if err != nil {
		return "", "", err
	}
	abs, rel, err := e.apiFile()
	if err != nil {
		return "", "", err
	}
	d, err := loadDoc(abs)
	if err != nil {
		return "", "", err
	}
	kind := ""
	if n := get(d.root, "种类"); n != nil {
		kind = n.Value
	}
	if kind == "状态机" || kind == "消息处理" {
		return "", "", fmt.Errorf("append-example: %s 的用例用 消息 / 超时 写,请人工添加", kind)
	}
	source := ""
	if n := get(d.root, "数据来源"); n != nil {
		source = n.Value
	}
	logic := ex.capture && kind == "计算" && len(ex.tables) <= 1 && (len(ex.tables) == 0 || ex.tables[0] == source)
	what := "用例"
	if logic {
		what = "计算例子"
		err = e.appendLogicExample(d, ex)
	} else {
		err = e.appendCase(d, ex, commandKinds[kind])
	}
	if err != nil {
		return "", "", err
	}
	if err := d.save(); err != nil {
		return "", "", err
	}
	return rel, fmt.Sprintf("%s 的设计书: 加了一个%s(%s),结果 = %s,由人填写正确的值", apiName(d), what, ex.desc, Pending), nil
}

func (e *editor) commentLines(ind string, ex *example) []string {
	out := []string{ind + "# " + e.remedyNote() + " — 结果由人确认后填写(把 " + Pending + " 换成正确的值)"}
	for _, c := range ex.comments {
		out = append(out, ind+"# "+commentText(c))
	}
	return out
}

func rowsText(rows []*yaml.Node) []string {
	var out []string
	for _, r := range rows {
		out = append(out, flowNode(r))
	}
	return out
}

func inputText(n *yaml.Node) string {
	if n == nil {
		return "{}"
	}
	return flowNode(n)
}

// appendLogicExample: top-level 计算例子 entry (created at the end of the file when absent).
func (e *editor) appendLogicExample(d *doc, ex *example) error {
	k, seq := pair(d.root, "计算例子")
	if k != nil && (seq.Kind != yaml.SequenceNode || len(seq.Content) == 0 || seq.Style&yaml.FlowStyle != 0) {
		return fmt.Errorf("计算例子 is not a block list; edit it by hand")
	}
	dash := "  "
	if seq != nil {
		dash = d.indentOf(seq.Content[0].Line)
	}
	in := dash + "  "
	entry := e.commentLines(dash, ex)
	entry = append(entry, dash+"- 说明: "+scalarText(strNode(ex.desc)), in+"输入: "+inputText(ex.input))
	var rows []*yaml.Node
	if len(ex.tables) == 1 {
		rows = ex.rows[ex.tables[0]]
	}
	if len(rows) == 0 {
		entry = append(entry, in+"输入行: []")
	} else {
		entry = append(entry, in+"输入行:")
		for _, r := range rowsText(rows) {
			entry = append(entry, in+"  - "+r)
		}
	}
	entry = append(entry, in+"结果: "+Pending)
	if seq != nil {
		return d.insert(endLine(seq), entry...)
	}
	return d.insert(d.lastContentLine(), append([]string{"", "计算例子:"}, entry...)...)
}

// usesNow: whether the API's examples must (and may) write 现在.
func usesNow(d *doc) bool {
	ex := get(d.root, "例子")
	if get(ex, "现在") != nil {
		return true
	}
	if cases := get(ex, "用例"); cases != nil {
		for _, c := range cases.Content {
			if get(c, "现在") != nil {
				return true
			}
		}
		if len(cases.Content) > 0 {
			return false
		}
	}
	for _, key := range []string{"派生参数", "操作", "设置", "固定条件", "关联", "嵌套", "子聚合"} {
		if mentionsNow(get(d.root, key)) {
			return true
		}
	}
	return false
}

func mentionsNow(n *yaml.Node) bool {
	if n == nil {
		return false
	}
	if n.Kind == yaml.ScalarNode && strings.Contains(n.Value, "现在") {
		return true
	}
	for i, c := range n.Content {
		if n.Kind == yaml.MappingNode && i%2 == 0 && (c.Value == "说明") {
			continue
		}
		if mentionsNow(c) {
			return true
		}
	}
	return false
}

// appendCase: a 例子.用例 entry; rows merged into 例子.准备数据.
func (e *editor) appendCase(d *doc, ex *example, command bool) error {
	now := ""
	if usesNow(d) {
		if ex.now == "" {
			return fmt.Errorf("this API uses 现在: the example needs the request time (capture.now / 现在)")
		}
		if exNow := get(get(d.root, "例子"), "现在"); exNow == nil || exNow.Value != ex.now {
			now = ex.now
		}
	}
	caseLines := func(dash string) []string {
		in := dash + "  "
		out := e.commentLines(dash, ex)
		out = append(out, dash+"- 说明: "+scalarText(strNode(ex.desc)))
		if now != "" {
			out = append(out, in+"现在: "+quote(now))
		}
		out = append(out, in+"输入: "+inputText(ex.input), in+"结果: "+Pending)
		if command {
			out = append(out, in+"之后: "+Pending)
		}
		return out
	}
	exKey, exVal := pair(d.root, "例子")
	if exKey == nil { // a whole new 例子 section at the end
		lines := []string{"", "例子:"}
		if now != "" {
			lines = append(lines, "  现在: "+quote(now))
			now = ""
		}
		if len(ex.tables) > 0 {
			lines = append(lines, "  准备数据:")
			for _, t := range ex.tables {
				lines = append(lines, "    "+t+":")
				for _, r := range rowsText(ex.rows[t]) {
					lines = append(lines, "      - "+r)
				}
			}
		}
		lines = append(lines, "  用例:")
		lines = append(lines, caseLines("    ")...)
		return d.insert(d.lastContentLine(), lines...)
	}
	if exVal.Kind != yaml.MappingNode || len(exVal.Content) == 0 {
		return fmt.Errorf("例子 is not a mapping; edit it by hand")
	}
	child := d.indentOf(exVal.Content[0].Line)
	for _, t := range ex.tables {
		if len(ex.rows[t]) == 0 {
			continue
		}
		if err := e.mergeRows(d, child, t, ex.rows[t]); err != nil {
			return err
		}
	}
	exVal = get(d.root, "例子")
	cases := get(exVal, "用例")
	if cases == nil {
		return d.insert(endLine(exVal), append([]string{child + "用例:"}, caseLines(child+"  ")...)...)
	}
	if cases.Kind != yaml.SequenceNode || len(cases.Content) == 0 || cases.Style&yaml.FlowStyle != 0 {
		return fmt.Errorf("例子.用例 is not a block list; edit it by hand")
	}
	return d.insert(endLine(cases), caseLines(d.indentOf(cases.Content[0].Line))...)
}

// mergeRows appends rows to 例子.准备数据.<table> (creating the table / the section when absent).
func (e *editor) mergeRows(d *doc, child, table string, rows []*yaml.Node) error {
	exVal := get(d.root, "例子")
	note := "# " + e.remedyNote() + " — 线上记录的行(其他用例的 之后 可能要一起确认)"
	prep := get(exVal, "准备数据")
	if prep == nil {
		after := exVal.Content[0].Line - 1 // first child of 例子
		if k, v := pair(exVal, "现在"); k != nil {
			after = endLine(v)
		}
		lines := []string{child + "准备数据:", child + "  " + table + ":", child + "    " + note}
		for _, r := range rowsText(rows) {
			lines = append(lines, child+"    - "+r)
		}
		return d.insert(after, lines...)
	}
	if prep.Kind != yaml.MappingNode || len(prep.Content) == 0 {
		return fmt.Errorf("例子.准备数据 is not a mapping; edit it by hand")
	}
	tind := d.indentOf(prep.Content[0].Line)
	list := get(prep, table)
	if list == nil {
		lines := []string{tind + table + ":", tind + "  " + note}
		for _, r := range rowsText(rows) {
			lines = append(lines, tind+"  - "+r)
		}
		return d.insert(endLine(prep), lines...)
	}
	if list.Kind != yaml.SequenceNode || len(list.Content) == 0 || list.Style&yaml.FlowStyle != 0 {
		return fmt.Errorf("例子.准备数据.%s is not a block list; edit it by hand", table)
	}
	dash := d.indentOf(list.Content[0].Line)
	lines := []string{dash + note}
	for _, r := range rowsText(rows) {
		lines = append(lines, dash+"- "+r)
	}
	return d.insert(endLine(list), lines...)
}
