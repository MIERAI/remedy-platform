package apifactory

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// addRule: a DB constraint rejected writes and the design book has no rule for it → a 业务规则 entry
// with 情况 / 结果 = 待确认 and a comment naming the constraint.
func (e *editor) addRule() (string, string, error) {
	table := fieldString(e.change.Fields, "table")
	constraint := fieldString(e.change.Fields, "constraint")
	if constraint == "" {
		return "", "", fmt.Errorf("add-rule needs fields.constraint")
	}
	abs, rel, err := e.apiFile()
	if err != nil {
		return "", "", err
	}
	d, err := loadDoc(abs)
	if err != nil {
		return "", "", err
	}
	where := "数据库约束 " + constraint
	if table != "" {
		where += "(表 " + table + ")"
	}
	entry := func(dash string) []string {
		return []string{
			dash + "# " + e.remedyNote() + " — " + commentText(where) + " 拒绝了写入,设计书里没有这条规则;情况和结果由人填写",
			dash + "- 情况: " + Pending,
			dash + "  结果: " + Pending,
		}
	}
	k, rules := pair(d.root, "业务规则")
	switch {
	case k == nil:
		at := d.lastContentLine()
		if ek, _ := pair(d.root, "例子"); ek != nil { // before 例子, as in the existing designs
			at = ek.Line - 1
			for at > 0 && strings.HasPrefix(strings.TrimSpace(d.lines[at-1]), "#") { // keep 例子's head comment with it
				at--
			}
			err = d.insert(at, append(append([]string{"业务规则:"}, entry("  ")...), "")...)
		} else {
			err = d.insert(at, append([]string{"", "业务规则:"}, entry("  ")...)...)
		}
	case rules.Kind != yaml.SequenceNode || len(rules.Content) == 0 || rules.Style&yaml.FlowStyle != 0:
		return "", "", fmt.Errorf("业务规则 is not a block list; edit it by hand")
	default:
		err = d.insert(endLine(rules), entry(d.indentOf(rules.Content[0].Line))...)
	}
	if err != nil {
		return "", "", err
	}
	if err := d.save(); err != nil {
		return "", "", err
	}
	return rel, fmt.Sprintf("%s 的设计书: 加了一条业务规则(%s),情况和结果待确认", apiName(d), where), nil
}

// domainFile: 领域.yaml next to the API's design file, or change.File when it is a 领域.yaml, or the
// only 领域.yaml in the checkout that has the table.
func (e *editor) domainFile(table string) (string, string, error) {
	if e.change.File != "" {
		abs, _, err := e.inside(e.change.File)
		if err != nil {
			return "", "", err
		}
		if filepath.Base(abs) != "领域.yaml" {
			abs = filepath.Join(filepath.Dir(abs), "领域.yaml")
		}
		return e.inside(abs)
	}
	if e.target.API != "" {
		abs, _, err := e.apiFile()
		if err != nil {
			return "", "", err
		}
		return e.inside(filepath.Join(filepath.Dir(abs), "领域.yaml"))
	}
	var found []string
	err := filepath.WalkDir(e.workdir, func(p string, de os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if de.IsDir() && de.Name() == ".git" {
			return filepath.SkipDir
		}
		if !de.IsDir() && de.Name() == "领域.yaml" {
			if d, err := loadDoc(p); err == nil && get(get(d.root, "表"), table) != nil {
				found = append(found, p)
			}
		}
		return nil
	})
	if err != nil {
		return "", "", err
	}
	if len(found) != 1 {
		return "", "", fmt.Errorf("table %s: found in %d 领域.yaml files; set change.file", table, len(found))
	}
	return e.inside(found[0])
}

var enumName = regexp.MustCompile(`[^A-Za-z0-9_]+`)

// addDomainValue: a value outside the domain mapping showed up in the data → add it to the column's
// 枚举 with its meaning (说明) `待确认`.
func (e *editor) addDomainValue() (string, string, error) {
	table := fieldString(e.change.Fields, "table")
	column := fieldString(e.change.Fields, "column")
	value := fieldString(e.change.Fields, "value")
	if table == "" || column == "" {
		return "", "", fmt.Errorf("add-domain-value needs fields.table and fields.column")
	}
	abs, rel, err := e.domainFile(table)
	if err != nil {
		return "", "", err
	}
	d, err := loadDoc(abs)
	if err != nil {
		return "", "", err
	}
	col := get(get(get(get(d.root, "表"), table), "列"), column)
	if col == nil {
		return "", "", fmt.Errorf("%s: no column 表.%s.列.%s", rel, table, column)
	}
	enum := get(col, "枚举")
	if enum == nil {
		return "", "", fmt.Errorf("%s: column %s.%s has no 枚举 (not a domain mapping); a human decides what to do", rel, table, column)
	}
	values := get(get(get(d.root, "枚举"), enum.Value), "值")
	if values == nil || values.Kind != yaml.MappingNode || len(values.Content) == 0 || values.Style&yaml.FlowStyle != 0 {
		return "", "", fmt.Errorf("%s: 枚举.%s.值 is not a block mapping; edit it by hand", rel, enum.Value)
	}
	name := Pending
	dbValue := Pending
	if value != "" {
		for i := 1; i < len(values.Content); i += 2 {
			if v := get(values.Content[i], "数据库值"); v != nil && v.Value == value {
				return "", "", fmt.Errorf("%s: 数据库值 %s is already in 枚举.%s", rel, value, enum.Value)
			}
		}
		name = "VALUE_" + strings.Trim(enumName.ReplaceAllString(value, "_"), "_")
		if name == "VALUE_" {
			name = Pending
		}
		dbValue = scalarText(&yaml.Node{Kind: yaml.ScalarNode, Tag: valueTag(value), Value: value})
	}
	if get(values, name) != nil {
		return "", "", fmt.Errorf("%s: 枚举.%s already has %s", rel, enum.Value, name)
	}
	ind := d.indentOf(values.Content[0].Line)
	note := "# " + e.remedyNote() + " — 数据里出现了映射以外的值"
	if value != "" {
		note += " " + value
	}
	note += ";名字和含义由人填写(也可能是脏数据: 那样的话关闭这个 PR 并写明理由)"
	line := ind + name + ": { 说明: " + Pending + ", 数据库值: " + dbValue + " }  " + note
	if err := d.insert(endLine(values), line); err != nil {
		return "", "", err
	}
	if err := d.save(); err != nil {
		return "", "", err
	}
	shown := value
	if shown == "" {
		shown = "(未知的值)"
	}
	return rel, fmt.Sprintf("领域 %s: 枚举 %s 加了值 %s(%s.%s),含义待确认", strings.TrimSpace(valueOf(d, "领域")), enum.Value, shown, table, column), nil
}

func valueOf(d *doc, key string) string {
	if n := get(d.root, key); n != nil {
		return n.Value
	}
	return ""
}

// valueTag: how a raw value would resolve as a plain YAML scalar.
func valueTag(v string) string {
	var n yaml.Node
	if err := yaml.Unmarshal([]byte(v), &n); err == nil && len(n.Content) == 1 && n.Content[0].Kind == yaml.ScalarNode {
		if t := n.Content[0].Tag; t == "!!int" || t == "!!float" {
			return t
		}
	}
	return "!!str"
}
