package i18n

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestCatalogComplete: every key has a text in every language.
func TestCatalogComplete(t *testing.T) {
	for k, e := range catalog {
		for _, l := range Langs {
			if strings.TrimSpace(e.raw(l)) == "" {
				t.Errorf("%s: no %s text", k, l)
			}
		}
	}
}

func (e entry) raw(l Lang) string {
	switch l {
	case JA:
		return e.ja
	case EN:
		return e.en
	}
	return e.zh
}

// verbRe: fmt verbs with an optional explicit argument index (%% excluded by the caller).
var verbRe = regexp.MustCompile(`%(\[(\d+)\])?[-+# 0]*[0-9]*(\.[0-9]+)?([a-zA-Z%])`)

// verbs: argument index → verb letter of a format string (implicit indexes numbered like fmt does).
func verbs(s string) (map[int]string, int) {
	out := map[int]string{}
	next := 1
	for _, m := range verbRe.FindAllStringSubmatch(s, -1) {
		if m[4] == "%" {
			continue
		}
		i := next
		if m[2] != "" {
			i, _ = strconv.Atoi(m[2])
		}
		out[i] = m[4]
		next = i + 1
	}
	return out, len(out)
}

// TestCatalogVerbs: the translations take the same arguments with the same verbs as zh (reordering via %[n]).
func TestCatalogVerbs(t *testing.T) {
	check := func(name string, e entry, langs []Lang) {
		ref, _ := verbs(e.raw(langs[0]))
		for _, l := range langs[1:] {
			got, _ := verbs(e.raw(l))
			if len(got) != len(ref) {
				t.Errorf("%s %s: verbs %v, %s has %v", name, l, got, langs[0], ref)
				continue
			}
			for i, v := range ref {
				if got[i] != v {
					t.Errorf("%s %s: argument %d is %%%s, %s has %%%s", name, l, i, got[i], langs[0], v)
				}
			}
		}
	}
	for k, e := range catalog {
		check(k, e, Langs)
	}
	for k, e := range rules {
		check("rule "+k, e, []Lang{JA, EN})
	}
}

// dynamic: key prefixes looked up with a computed suffix (i18n.Lookup("symptom." + kind), ...).
var dynamic = []string{"symptom.", "pr.layer.", "pr.layerwhy.", "exclude.", "probe.", "zoo.outcome."}

// TestCatalogKeysUsed: every literal key in the code exists, and every catalog key is used (literally or by a
// dynamic prefix) — no missing and no dead entries.
func TestCatalogKeysUsed(t *testing.T) {
	root := filepath.Join("..", "..")
	used := map[string]bool{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == ".git" || d.Name() == "testdata" || d.Name() == "node_modules") {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") || strings.Contains(p, filepath.Join("internal", "i18n")) {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), p, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if x, ok := sel.X.(*ast.Ident); !ok || x.Name != "i18n" {
				return true
			}
			arg := -1
			switch sel.Sel.Name {
			case "T", "Lookup", "All":
				arg = 0
			case "In":
				arg = 1
			}
			if arg < 0 || len(call.Args) <= arg {
				return true
			}
			lit, ok := call.Args[arg].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			k, _ := strconv.Unquote(lit.Value)
			used[k] = true
			if _, ok := catalog[k]; !ok {
				t.Errorf("%s: key %q is not in the catalog", p, k)
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var dead []string
	for k := range catalog {
		if used[k] {
			continue
		}
		dyn := false
		for _, p := range dynamic {
			dyn = dyn || strings.HasPrefix(k, p)
		}
		if !dyn {
			dead = append(dead, k)
		}
	}
	sort.Strings(dead)
	if len(dead) > 0 {
		t.Errorf("catalog keys never used: %v", dead)
	}
}

var varRe = regexp.MustCompile(`\$[a-z_]+`)

// TestRuleTranslations: every text field of the shipped rules (rules/*.yaml) has ja and en, with the same
// template variables; no translation of a rule or field that does not exist.
func TestRuleTranslations(t *testing.T) {
	files, _ := filepath.Glob(filepath.Join("..", "..", "rules", "*.yaml"))
	if len(files) == 0 {
		t.Fatal("no rules")
	}
	want := map[string]string{}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		dec := yaml.NewDecoder(strings.NewReader(string(b)))
		for {
			var r struct {
				ID     string `yaml:"id"`
				Cause  string `yaml:"cause"`
				Manual string `yaml:"manual"`
				Fix    *struct {
					Fields map[string]any `yaml:"fields"`
				} `yaml:"fix"`
				Mitigation *struct {
					Why string `yaml:"why"`
				} `yaml:"mitigation"`
			}
			if err := dec.Decode(&r); err != nil {
				break
			}
			if r.Cause != "" {
				want[r.ID+".cause"] = r.Cause
			}
			if r.Manual != "" {
				want[r.ID+".manual"] = r.Manual
			}
			if r.Fix != nil {
				for _, k := range []string{"title", "body"} {
					if s, ok := r.Fix.Fields[k].(string); ok && s != "" {
						want[r.ID+".fix."+k] = s
					}
				}
			}
			if r.Mitigation != nil && r.Mitigation.Why != "" {
				want[r.ID+".mitigation.why"] = r.Mitigation.Why
			}
		}
	}
	vars := func(s string) string {
		v := varRe.FindAllString(s, -1)
		sort.Strings(v)
		return strings.Join(v, " ")
	}
	for k, zh := range want {
		e, ok := rules[k]
		if !ok {
			t.Errorf("rule text %s has no translation", k)
			continue
		}
		if e.zh != "" {
			t.Errorf("%s: zh belongs in the rule file, not the catalog", k)
		}
		for _, l := range []Lang{JA, EN} {
			s := e.raw(l)
			if strings.TrimSpace(s) == "" {
				t.Errorf("%s: no %s text", k, l)
			} else if vars(s) != vars(zh) {
				t.Errorf("%s %s: variables %q, the rule has %q", k, l, vars(s), vars(zh))
			}
		}
	}
	for k := range rules {
		if _, ok := want[k]; !ok {
			t.Errorf("translation %s: no such rule text", k)
		}
	}
}

func TestLanguageSelection(t *testing.T) {
	restore := Use(JA)
	if Current() != JA || T("pr.h.what") != "何が起きたか" || Rule("deploy-regression-rollback", "cause", "x") == "x" {
		t.Fatal("ja not in effect")
	}
	if l, ok := Explicit(); !ok || l != JA {
		t.Fatal("explicit")
	}
	restore()
	t.Setenv(EnvVar, "")
	if Current() != ZH || Rule("deploy-regression-rollback", "cause", "x") != "x" {
		t.Fatal("default is not zh")
	}
	if _, ok := Explicit(); ok {
		t.Fatal("default must not be explicit")
	}
	t.Setenv(EnvVar, "en-US")
	if Current() != EN || In(ZH, "pr.h.what") != "发生了什么" || T("no.such.key") != "!no.such.key!" {
		t.Fatal("env / fallback")
	}
	if _, err := Parse("fr"); err == nil {
		t.Fatal("fr accepted")
	}
	if got := All("pr.by.human"); len(got) != 2 { // zh and ja are both 人
		t.Fatalf("All dedupes: %v", got)
	}
}
