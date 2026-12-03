package rule

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

const sample = `
schema: rule/v1
id: sample
category: hotspot
when: { symptom: [latency-burn], target_kind: [factory-api] }
evidence:
  - { name: top3, source: prometheus, query: 'max(factory_hotkey_top_share{api="$api",top="3"})', window: 1h }
  - { name: cpu, source: prometheus, query: 'cpu{namespace="$namespace",pod=~"$name-.*"}' }
  - { name: dflt, source: literal, query: '$label_default_qps' }
match: label.concurrent != "是" and top3 >= 0.8 && cpu < 0.7 and dflt > 0
cause: 热点
layer: L2
excludes: [L1-scale-out]
fix:
  plugin: api-factory
  op: set
  path: 同时抢
  value: 是
  file: $label_design_file
  fields: { nested: { a: [ "$annotation_summary", 3 ] } }
verify: { source: prometheus, query: 'p99{api="$api"}', expect: '< $label_p99', within: 7d, hold: 1h }
`

func symptom() contract.Symptom {
	return contract.Symptom{
		Kind: "latency-burn",
		Target: contract.Target{Kind: "factory-api", API: "inventory.adjust-stock", Namespace: "ns", Name: "inv",
			Labels: map[string]string{"design_file": "design/inv.yaml", "concurrent": "不确定", "default_qps": "20", "p99": "0.5"}},
		Labels:      map[string]string{"concurrent": "是", "extra": "x"},
		Annotations: map[string]string{"summary": "慢"},
	}
}

func f(v float64) *float64 { return &v }

func mustParse(t *testing.T, y string) *Compiled {
	t.Helper()
	rs, err := Parse([]byte(y), "t.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 1 {
		t.Fatalf("want 1 rule, got %d", len(rs))
	}
	return rs[0]
}

func TestParseRenderMatch(t *testing.T) {
	c := mustParse(t, sample)
	if !c.Applies(symptom()) {
		t.Fatal("should apply")
	}
	s2 := symptom()
	s2.Kind = "availability-burn"
	if c.Applies(s2) {
		t.Fatal("should not apply to availability-burn")
	}
	r, err := c.Render(symptom())
	if err != nil {
		t.Fatal(err)
	}
	if got := r.Evidence[0].Query; got != `max(factory_hotkey_top_share{api="inventory.adjust-stock",top="3"})` {
		t.Fatalf("query: %s", got)
	}
	if got := r.Evidence[1].Query; got != `cpu{namespace="ns",pod=~"inv-.*"}` {
		t.Fatalf("query: %s", got)
	}
	if r.Evidence[2].Query != "20" {
		t.Fatalf("literal: %s", r.Evidence[2].Query)
	}
	if r.Fix.File != "design/inv.yaml" || r.Fix.Value != "是" {
		t.Fatalf("fix: %+v", r.Fix)
	}
	nested := r.Fix.Fields["nested"].(map[string]any)["a"].([]any)
	if nested[0] != "慢" || nested[1] != float64(3) {
		t.Fatalf("nested: %#v", nested)
	}
	if r.Verify.Expect != "< 0.5" {
		t.Fatalf("verify expect: %s", r.Verify.Expect)
	}
	// The source rule is not modified by rendering.
	if c.Fix.File != "$label_design_file" {
		t.Fatal("render mutated the rule")
	}

	labels := NewVars(symptom()).Labels()
	if labels["concurrent"] != "不确定" || labels["extra"] != "x" {
		t.Fatalf("labels: target first, then symptom: %v", labels)
	}
	m := c.Eval(map[string]*float64{"top3": f(0.93), "cpu": f(0.3), "dflt": f(20)}, labels)
	if !m.Matched {
		t.Fatalf("should match: %s", m.Reason)
	}
	if cl := m.Claims["top3"]; cl.Expect != "top3 >= 0.8" || !cl.Holds {
		t.Fatalf("claim: %+v", cl)
	}
	m = c.Eval(map[string]*float64{"top3": f(0.93), "cpu": f(0.9), "dflt": f(20)}, labels)
	if m.Matched || !strings.Contains(m.Reason, "cpu") || m.Claims["cpu"].Holds {
		t.Fatalf("high cpu should not match: %+v", m)
	}
	m = c.Eval(map[string]*float64{"top3": f(math.NaN()), "cpu": f(0.3), "dflt": f(20)}, labels)
	if m.Matched || !strings.Contains(m.Reason, "缺少证据: top3") {
		t.Fatalf("NaN should not match: %+v", m)
	}
	m = c.Eval(map[string]*float64{"top3": f(0.9), "cpu": f(0.3)}, labels)
	if m.Matched || !strings.Contains(m.Reason, "dflt") {
		t.Fatalf("missing should not match: %+v", m)
	}
	labels["concurrent"] = "是"
	m = c.Eval(map[string]*float64{"top3": f(0.93), "cpu": f(0.3), "dflt": f(20)}, labels)
	if m.Matched {
		t.Fatal("concurrent=是 should not match")
	}
}

func TestRenderUnknownVariable(t *testing.T) {
	c := mustParse(t, sample)
	s := symptom()
	delete(s.Target.Labels, "design_file")
	s.Target.Namespace = ""
	_, err := c.Render(s)
	if err == nil || !strings.Contains(err.Error(), "design_file") || !strings.Contains(err.Error(), "$namespace") {
		t.Fatalf("want errors for missing design_file and namespace, got %v", err)
	}
	s = symptom()
	s.Target.API = `x"}or vector(1)`
	if _, err := c.Render(s); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("query injection must be rejected, got %v", err)
	}
}

func TestValidation(t *testing.T) {
	cases := map[string]struct{ from, to, want string }{
		"schema":         {"schema: rule/v1", "schema: rule/v2", "schema must be"},
		"layer":          {"layer: L2", "layer: L9", "unknown layer"},
		"dup evidence":   {"name: cpu,", "name: top3,", "duplicate name"},
		"bad var":        {"$label_design_file", "$labels_design_file", "unknown template variable $labels_design_file"},
		"match compiles": {"and dflt > 0", "and nosuch > 0", "unknown name nosuch"},
		"L0 with fix":    {"layer: L2", "layer: L0", "L0 means no fix"},
		"unknown field":  {"excludes:", "exclude:", "unknown field"},
		"expect":         {"expect: '< $label_p99'", "expect: 'about 0.5'", "want '<op> <value>'"},
		"reserved":       {"name: cpu,", "name: label,", "reserved"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			y := strings.Replace(sample, tc.from, tc.to, 1)
			if y == sample {
				t.Fatal("replacement did not apply")
			}
			_, err := Parse([]byte(y), "t.yaml")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %q, got %v", tc.want, err)
			}
		})
	}
	// Fix (or manual) required unless L0.
	y := sample[:strings.Index(sample, "fix:")]
	if _, err := Parse([]byte(y), "t.yaml"); err == nil || !strings.Contains(err.Error(), "fix (or manual: the change a human makes) is required") {
		t.Fatalf("want fix required, got %v", err)
	}
	// manual instead of a fix: a human change; templated; not with a fix, not for L0 / L3
	if _, err := Parse([]byte(y+"manual: \"raise the quota of $namespace\"\n"), "t.yaml"); err != nil {
		t.Fatalf("manual: %v", err)
	}
	for want, yy := range map[string]string{
		"exclusive":  sample + "manual: \"x\"\n",
		"L0 means":   strings.Replace(y, "layer: L2", "layer: L0", 1) + "manual: \"x\"\n",
		"are issues": strings.Replace(y, "layer: L2", "layer: L3", 1) + "manual: \"x\"\n",
		"unknown":    y + "manual: \"$nosuch\"\n",
	} {
		if _, err := Parse([]byte(yy), "t.yaml"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q, got %v", want, err)
		}
	}
}

func TestSetLoadNeedsEvidenceNames(t *testing.T) {
	y := strings.Replace(sample, "op: set", "op: set-load", 1)
	if _, err := Parse([]byte(y), "t.yaml"); err == nil || !strings.Contains(err.Error(), "qps_evidence") {
		t.Fatalf("want set-load error, got %v", err)
	}
	y = strings.Replace(y, "fields: { nested: { a: [ \"$annotation_summary\", 3 ] } }", "fields: { qps_evidence: top3, p99_evidence: cpu }", 1)
	if _, err := Parse([]byte(y), "t.yaml"); err != nil {
		t.Fatal(err)
	}
}

func TestLoadDirDuplicatesAndLint(t *testing.T) {
	dir := t.TempDir()
	write := func(name, y string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(y), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("a.yaml", sample)
	write("b.yaml", strings.Replace(sample, "id: sample", "id: other", 1))
	set, err := LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if lint := set.Lint(); len(lint) != 1 || !strings.Contains(lint[0], "other 和 sample") {
		t.Fatalf("want a tie lint, got %v", lint)
	}
	write("b.yaml", strings.Replace(strings.Replace(sample, "id: sample", "id: other", 1), "layer: L2", "layer: L2\npriority: 5", 1))
	set, err = LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if lint := set.Lint(); len(lint) != 0 {
		t.Fatalf("no tie expected: %v", lint)
	}
	write("c.yml", sample)
	if _, err := LoadDir(dir); err == nil || !strings.Contains(err.Error(), "duplicate rule id") {
		t.Fatalf("want duplicate id, got %v", err)
	}
}

func TestCheckTemplate(t *testing.T) {
	for s, ok := range map[string]bool{
		"$api":        true,
		"a$$b":        true,
		"$label_x":    true,
		"$label_":     false,
		"$foo":        false,
		"cost $ 3":    false,
		"$annotation": false,
	} {
		if err := CheckTemplate(s); (err == nil) != ok {
			t.Errorf("%q: ok=%v err=%v", s, ok, err)
		}
	}
}

func TestVerifyWindowAndCauseLint(t *testing.T) {
	base := func(v contract.VerifySpec) contract.Rule {
		return contract.Rule{Schema: contract.SchemaRule, ID: "w", Category: "c", Cause: "x", Layer: contract.L0NoFix,
			When:     contract.RuleWhen{Symptom: []string{"latency-burn"}},
			Evidence: []contract.RuleEvidence{{Name: "a", Source: "prometheus", Query: "up"}},
			Match:    "a > 0", Verify: &v}
	}
	for _, c := range []struct {
		v    contract.VerifySpec
		want string // "" = ok
	}{
		{contract.VerifySpec{Source: "prometheus", Query: "q", Expect: "< 1", Within: "7d", Hold: "1h"}, ""},
		{contract.VerifySpec{Source: "prometheus", Query: "q", Expect: "< 1", Within: "7d", Hold: "7d"}, "never be confirmed"},
		{contract.VerifySpec{Source: "prometheus", Query: "rate(x[2h])", Expect: "< 1", Within: "3h", Hold: "1h"}, "never be confirmed"},
		{contract.VerifySpec{Source: "prometheus", Query: "q", Expect: "< 1", Within: "1h"}, "never be confirmed"}, // default hold 1h
		{contract.VerifySpec{Source: "prometheus", Query: "q", Expect: "< 1", Within: "1d", Cause: &contract.VerifyCheck{Source: "prometheus", Query: "deriv(h[30m])"}}, "verify.cause"},
		{contract.VerifySpec{Source: "prometheus", Query: "q", Expect: "< 1", Within: "1d", Cause: &contract.VerifyCheck{Source: "prometheus", Query: "deriv(h[30m])", Expect: "< 1e7"}}, ""},
	} {
		_, err := Compile(base(c.v))
		if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%+v: err=%v want %q", c.v, err, c.want)
		}
	}
}
