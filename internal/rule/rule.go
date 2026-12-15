// Package rule: loads, validates, templates and evaluates rule/v1 files (docs/design.md §4.1).
//
// A rule is YAML authored by humans; it is decoded through its JSON form so the json tags of
// contract.Rule are the single field naming (unknown fields are an error).
//
// The match expression (github.com/expr-lang/expr) sees:
//   - every evidence name as a float64 (a missing or NaN value makes the rule not match, with a reason);
//   - label: the merged string labels (target labels first, then symptom labels), for conditions on
//     context such as label.concurrent != "是".
//
// Evidence with source "literal" is resolved by the engine itself: its templated query is parsed as a
// number (e.g. query "$label_default_qps" → 20). This is how numeric context (platform defaults) enters
// the match and the claims without a live query.
package rule

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/ast"
	"github.com/expr-lang/expr/parser"
	"github.com/expr-lang/expr/vm"
	"gopkg.in/yaml.v3"

	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/verify"
)

// SourceLiteral: built-in evidence source; the templated query is the value itself (a number).
const SourceLiteral = "literal"

// LabelEnv: the name under which the merged labels are visible in match expressions.
const LabelEnv = "label"

// OpSetLoad: fix op whose Fields name two evidences (qps_evidence, p99_evidence); the diagnose step
// copies their values into Fields as qps and p99_seconds (templating cannot compute numbers).
const (
	OpSetLoad        = "set-load"
	FieldQPSEvidence = "qps_evidence"
	FieldP99Evidence = "p99_evidence"
	FieldQPS         = "qps"
	FieldP99Seconds  = "p99_seconds"
)

var (
	idRe       = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	evNameRe   = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	expectRe   = regexp.MustCompile(`^\s*(<=|>=|==|!=|<|>)\s*\S+\s*$`)
	reservedEv = map[string]bool{LabelEnv: true, "and": true, "or": true, "not": true, "in": true,
		"true": true, "false": true, "nil": true, "matches": true, "contains": true, "let": true, "if": true, "else": true}
)

// Compiled: a validated rule with its compiled match expression.
type Compiled struct {
	contract.Rule
	File string // where it was loaded from (for messages)

	program *vm.Program
	// conjuncts: the top-level conjuncts of match (split on and / &&), each with the evidence names it
	// refers to. They make Claim.Expect / Holds and the no-match reason specific.
	conjuncts []conjunct
}

type conjunct struct {
	text     string
	program  *vm.Program
	evidence map[string]bool
}

// Set: a loaded rule directory.
type Set struct {
	Rules []*Compiled // sorted by id
}

// Get returns the rule with the given id.
func (s *Set) Get(id string) (*Compiled, bool) {
	for _, r := range s.Rules {
		if r.ID == id {
			return r, true
		}
	}
	return nil, false
}

// LoadDir loads every *.yaml / *.yml file in dir (not recursive). Each file may hold several YAML
// documents. All problems are reported together.
func LoadDir(dir string) (*Set, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if ext := filepath.Ext(e.Name()); ext == ".yaml" || ext == ".yml" {
			files = append(files, filepath.Join(dir, e.Name()))
		}
	}
	sort.Strings(files)
	var rules []*Compiled
	var errs []error
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		rs, err := Parse(data, f)
		if err != nil {
			errs = append(errs, err)
		}
		rules = append(rules, rs...)
	}
	set, err := NewSet(rules)
	if err != nil {
		errs = append(errs, err)
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return set, nil
}

// NewSet checks cross-rule constraints (unique ids) and sorts by id.
func NewSet(rules []*Compiled) (*Set, error) {
	seen := map[string]string{}
	var errs []error
	for _, r := range rules {
		if prev, dup := seen[r.ID]; dup {
			errs = append(errs, fmt.Errorf("%s: duplicate rule id %q (also in %s)", r.File, r.ID, prev))
			continue
		}
		seen[r.ID] = r.File
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	sorted := append([]*Compiled(nil), rules...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].ID < sorted[j].ID })
	return &Set{Rules: sorted}, nil
}

// Parse decodes and compiles every rule document in data. file is used in messages only.
func Parse(data []byte, file string) ([]*Compiled, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var out []*Compiled
	var errs []error
	for i := 0; ; i++ {
		var doc any
		if err := dec.Decode(&doc); err == io.EOF {
			break
		} else if err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		if doc == nil {
			continue
		}
		where := file
		if i > 0 {
			where = fmt.Sprintf("%s#%d", file, i+1)
		}
		js, err := json.Marshal(doc)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", where, err))
			continue
		}
		var r contract.Rule
		jd := json.NewDecoder(bytes.NewReader(js))
		jd.DisallowUnknownFields()
		if err := jd.Decode(&r); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", where, err))
			continue
		}
		c, err := Compile(r)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", where, err))
			continue
		}
		c.File = where
		out = append(out, c)
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return out, nil
}

// Compile validates one rule and compiles its match expression.
func Compile(r contract.Rule) (*Compiled, error) {
	var errs []error
	bad := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }

	if r.Schema != contract.SchemaRule {
		bad("schema must be %q, got %q", contract.SchemaRule, r.Schema)
	}
	if !idRe.MatchString(r.ID) {
		bad("id %q: want lowercase letters, digits and '-'", r.ID)
	}
	if r.Category == "" {
		bad("category is required")
	}
	if r.Knowledge != nil {
		if err := r.Knowledge.Check(contract.KnowledgeRule, r.ID); err != nil {
			bad("%v", err)
		}
	}
	if r.Cause == "" {
		bad("cause is required")
	}
	switch r.Layer {
	case contract.L0NoFix, contract.L1Config, contract.L2Spec, contract.L3Code, contract.L4Factory:
	default:
		bad("unknown layer %q (want L0..L4)", r.Layer)
	}
	if len(r.Evidence) == 0 {
		bad("at least one evidence is required")
	}
	names := map[string]bool{}
	for i, e := range r.Evidence {
		switch {
		case !evNameRe.MatchString(e.Name):
			bad("evidence[%d]: name %q: want [a-z][a-z0-9_]*", i, e.Name)
		case reservedEv[e.Name]:
			bad("evidence[%d]: name %q is reserved", i, e.Name)
		case names[e.Name]:
			bad("evidence[%d]: duplicate name %q", i, e.Name)
		}
		names[e.Name] = true
		if e.Source == "" {
			bad("evidence %q: source is required", e.Name)
		}
		if strings.TrimSpace(e.Query) == "" {
			bad("evidence %q: query is required", e.Name)
		}
		if err := CheckTemplate(e.Query); err != nil {
			bad("evidence %q: %v", e.Name, err)
		}
	}
	switch {
	case r.Layer == contract.L0NoFix:
		if r.Fix != nil || r.Manual != "" {
			bad("layer L0 means no fix; remove fix / manual")
		}
	case r.Fix != nil && r.Manual != "":
		bad("fix and manual are exclusive (manual = no plugin makes this change)")
	case r.Fix == nil && r.Manual == "":
		bad("fix (or manual: the change a human makes) is required for layer %s", r.Layer)
	case r.Manual != "" && (r.Layer == contract.L3Code || r.Layer == contract.L4Factory):
		bad("manual is for L1 / L2 changes outside the fixer plugins; %s causes are issues", r.Layer)
	}
	if err := CheckTemplate(r.Manual); err != nil {
		bad("manual: %v", err)
	}
	if err := CheckTemplate(r.Cause); err != nil {
		bad("cause: %v", err)
	}
	if t := r.Target; t != nil {
		if t.Kind == "" || t.Name == "" {
			bad("target: kind and name are required")
		}
		for _, s := range []string{t.Kind, t.Name, t.Namespace} {
			if err := CheckTemplate(s); err != nil {
				bad("target: %v", err)
			}
		}
	}
	if r.Fix != nil {
		if r.Fix.Plugin == "" || r.Fix.Op == "" {
			bad("fix: plugin and op are required")
		}
		if err := checkFixTemplates(*r.Fix); err != nil {
			bad("fix: %v", err)
		}
		if r.Fix.Op == OpSetLoad {
			for _, k := range []string{FieldQPSEvidence, FieldP99Evidence} {
				v, _ := r.Fix.Fields[k].(string)
				if !names[v] {
					bad("fix: op %s needs fields.%s naming one of the evidences, got %v", OpSetLoad, k, r.Fix.Fields[k])
				}
			}
		}
	}
	if v := r.Verify; v != nil {
		errs = append(errs, VerifyErrors(*v)...)
	}
	if m := r.Mitigation; m != nil {
		switch {
		case r.Layer == contract.L0NoFix:
			bad("mitigation: layer L0 (external cause) takes no mitigation")
		case m.Fix.Plugin == "" || m.Fix.Op == "":
			bad("mitigation.fix: plugin and op are required")
		case !ai.IsMitigationOp(m.Fix.Plugin, m.Fix.Op):
			bad("mitigation.fix: %s/%s is not a mitigation op (allowed: %s)", m.Fix.Plugin, m.Fix.Op, strings.Join(ai.MitigationOps(), ", "))
		}
		if err := checkFixTemplates(m.Fix); err != nil {
			bad("mitigation.fix: %v", err)
		}
		if err := CheckTemplate(m.Why); err != nil {
			bad("mitigation.why: %v", err)
		}
		if v := m.Verify; v != nil {
			for _, err := range VerifyErrors(*v) {
				bad("mitigation.%v", err)
			}
		}
	}
	if len(errs) > 0 {
		return nil, fmt.Errorf("rule %q: %w", r.ID, errors.Join(errs...))
	}

	if strings.TrimSpace(r.Match) == "" {
		return nil, fmt.Errorf("rule %q: match is required", r.ID)
	}
	env := compileEnv(r)
	prog, err := expr.Compile(r.Match, expr.Env(env), expr.AsBool())
	if err != nil {
		return nil, fmt.Errorf("rule %q: match: %w", r.ID, err)
	}
	c := &Compiled{Rule: r, program: prog}
	if err := c.splitClaims(env); err != nil {
		return nil, fmt.Errorf("rule %q: match: %w", r.ID, err)
	}
	return c, nil
}

func compileEnv(r contract.Rule) map[string]any {
	env := map[string]any{LabelEnv: map[string]string{}}
	for _, e := range r.Evidence {
		env[e.Name] = float64(0)
	}
	return env
}

// splitClaims records the top-level conjuncts of match and which evidence each refers to.
func (c *Compiled) splitClaims(env map[string]any) error {
	tree, err := parser.Parse(c.Match)
	if err != nil {
		return err
	}
	var nodes []ast.Node
	var split func(n ast.Node)
	split = func(n ast.Node) {
		if b, ok := n.(*ast.BinaryNode); ok && (b.Operator == "and" || b.Operator == "&&") {
			split(b.Left)
			split(b.Right)
			return
		}
		nodes = append(nodes, n)
	}
	split(tree.Node)
	for _, n := range nodes {
		refs := map[string]bool{}
		collectIdents(n, refs)
		evs := map[string]bool{}
		for name := range refs {
			if _, isEv := env[name]; isEv && name != LabelEnv {
				evs[name] = true
			}
		}
		text := n.String()
		p, err := expr.Compile(text, expr.Env(env), expr.AsBool())
		if err != nil {
			return err
		}
		c.conjuncts = append(c.conjuncts, conjunct{text: text, program: p, evidence: evs})
	}
	return nil
}

// expectFor: the conjuncts that refer to evidence name, joined with &&.
func (c *Compiled) expectFor(name string) []conjunct {
	var out []conjunct
	for _, cj := range c.conjuncts {
		if cj.evidence[name] {
			out = append(out, cj)
		}
	}
	return out
}

func joinText(cs []conjunct) string {
	var parts []string
	for _, c := range cs {
		parts = append(parts, c.text)
	}
	return strings.Join(parts, " && ")
}

type identCollector struct{ refs map[string]bool }

func (v identCollector) Visit(n *ast.Node) {
	if id, ok := (*n).(*ast.IdentifierNode); ok {
		v.refs[id.Value] = true
	}
}

func collectIdents(n ast.Node, refs map[string]bool) {
	ast.Walk(&n, identCollector{refs})
}

// Applies reports whether the rule's when matches the symptom (empty lists = any).
func (c *Compiled) Applies(s contract.Symptom) bool {
	return inOrEmpty(c.When.Symptom, s.Kind) && inOrEmpty(c.When.TargetKind, s.Target.Kind)
}

func inOrEmpty(list []string, v string) bool {
	if len(list) == 0 {
		return true
	}
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

var rangeRe = regexp.MustCompile(`\[(\d+[smhdw])(?::[^\]]*)?\]`)

// checkVerifyWindows: within must leave room for the condition to hold for `hold` after the query's own
// lookback window (e.g. [1h]) has rolled past the pre-fix data; otherwise the incident can never resolve.
func checkVerifyWindows(v contract.VerifySpec) error {
	if v.Within == "" {
		return nil
	}
	within, err := verify.ParseDuration(v.Within)
	if err != nil {
		return fmt.Errorf("within: %w", err)
	}
	hold := verify.DefaultHold
	if v.Hold != "" {
		if hold, err = verify.ParseDuration(v.Hold); err != nil {
			return fmt.Errorf("hold: %w", err)
		}
	}
	var lookback time.Duration
	queries := []string{v.Query}
	if v.Cause != nil {
		queries = append(queries, v.Cause.Query)
	}
	for _, q := range queries {
		for _, m := range rangeRe.FindAllStringSubmatch(q, -1) {
			if d, err := verify.ParseDuration(m[1]); err == nil && d > lookback {
				lookback = d
			}
		}
	}
	if within <= hold+lookback {
		return fmt.Errorf("within %s must be longer than hold %s + query window %s, or the fix can never be confirmed", v.Within, hold, lookback)
	}
	return nil
}
