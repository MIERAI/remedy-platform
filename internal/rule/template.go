package rule

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
)

// Template variables (design §4.1):
//
//	$api, $namespace, $name    the symptom target's fields (must be non-empty)
//	$label_<k>                 target label k, else symptom label k (may be an empty string if set)
//	$annotation_<k>            symptom annotation k
//	$$                         a literal $
//
// Anything else after $ is an error, and so is a variable without a value: a rule must never run a
// query with a silently empty selector.
var varRe = regexp.MustCompile(`\$(\$|[A-Za-z_][A-Za-z0-9_]*)`)

// CheckTemplate validates the variable names in s without a symptom.
func CheckTemplate(s string) error {
	var errs []error
	for _, m := range varRe.FindAllStringSubmatch(s, -1) {
		if !knownVar(m[1]) {
			errs = append(errs, fmt.Errorf("unknown template variable $%s", m[1]))
		}
	}
	if strings.Contains(varRe.ReplaceAllString(s, ""), "$") {
		errs = append(errs, fmt.Errorf("dangling $ in %q", s))
	}
	return errors.Join(errs...)
}

func knownVar(v string) bool {
	switch {
	case v == "$", v == "api", v == "namespace", v == "name":
		return true
	case strings.HasPrefix(v, "label_") && len(v) > len("label_"):
		return true
	case strings.HasPrefix(v, "annotation_") && len(v) > len("annotation_"):
		return true
	}
	return false
}

// Vars: the variable values available for one symptom.
type Vars struct {
	s contract.Symptom
}

func NewVars(s contract.Symptom) Vars { return Vars{s} }

// Labels: target labels, then symptom labels (target wins on conflict).
func (v Vars) Labels() map[string]string {
	out := map[string]string{}
	for k, x := range v.s.Labels {
		out[k] = x
	}
	for k, x := range v.s.Target.Labels {
		out[k] = x
	}
	return out
}

func (v Vars) lookup(name string) (string, error) {
	switch {
	case name == "$":
		return "$", nil
	case name == "api", name == "namespace", name == "name":
		val := map[string]string{"api": v.s.Target.API, "namespace": v.s.Target.Namespace, "name": v.s.Target.Name}[name]
		if val == "" {
			return "", fmt.Errorf("$%s: the symptom's target has no %s", name, name)
		}
		return val, nil
	case strings.HasPrefix(name, "label_"):
		k := strings.TrimPrefix(name, "label_")
		if x, ok := v.s.Target.Labels[k]; ok {
			return x, nil
		}
		if x, ok := v.s.Labels[k]; ok {
			return x, nil
		}
		return "", fmt.Errorf("$%s: no target or symptom label %q", name, k)
	case strings.HasPrefix(name, "annotation_"):
		k := strings.TrimPrefix(name, "annotation_")
		if x, ok := v.s.Annotations[k]; ok {
			return x, nil
		}
		return "", fmt.Errorf("$%s: no symptom annotation %q", name, k)
	}
	return "", fmt.Errorf("unknown template variable $%s", name)
}

// Expand replaces the variables in s.
func (v Vars) Expand(s string) (string, error) {
	var errs []error
	out := varRe.ReplaceAllStringFunc(s, func(m string) string {
		val, err := v.lookup(m[1:])
		if err != nil {
			errs = append(errs, err)
			return m
		}
		return val
	})
	return out, errors.Join(errs...)
}

// ExpandQuery is Expand for query strings: substituted values must not be able to break out of a
// quoted PromQL / LogQL label matcher (labels come from alerts: untrusted).
func (v Vars) ExpandQuery(s string) (string, error) {
	var errs []error
	out := varRe.ReplaceAllStringFunc(s, func(m string) string {
		val, err := v.lookup(m[1:])
		if err != nil {
			errs = append(errs, err)
			return m
		}
		if m != "$$" && strings.ContainsAny(val, "\"\\\n\r`{}") {
			errs = append(errs, fmt.Errorf("%s: value %q contains characters not allowed in a query", m, val))
			return m
		}
		return val
	})
	return out, errors.Join(errs...)
}

// expandAny templates every string inside v (maps and slices are copied).
func (v Vars) expandAny(x any) (any, error) {
	switch t := x.(type) {
	case string:
		return v.Expand(t)
	case map[string]any:
		out := make(map[string]any, len(t))
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var errs []error
		for _, k := range keys {
			y, err := v.expandAny(t[k])
			errs = append(errs, err)
			out[k] = y
		}
		return out, errors.Join(errs...)
	case []any:
		out := make([]any, len(t))
		var errs []error
		for i := range t {
			y, err := v.expandAny(t[i])
			errs = append(errs, err)
			out[i] = y
		}
		return out, errors.Join(errs...)
	default:
		return x, nil
	}
}

func checkAny(x any) error {
	switch t := x.(type) {
	case string:
		return CheckTemplate(t)
	case map[string]any:
		var errs []error
		for _, y := range t {
			errs = append(errs, checkAny(y))
		}
		return errors.Join(errs...)
	case []any:
		var errs []error
		for _, y := range t {
			errs = append(errs, checkAny(y))
		}
		return errors.Join(errs...)
	}
	return nil
}

func checkFixTemplates(f contract.FixSpec) error {
	errs := []error{CheckTemplate(f.Plugin), CheckTemplate(f.Op), CheckTemplate(f.File), CheckTemplate(f.Path), checkAny(f.Value)}
	for _, y := range f.Fields {
		errs = append(errs, checkAny(y))
	}
	for _, s := range f.NeedsHuman {
		errs = append(errs, CheckTemplate(s))
	}
	return errors.Join(errs...)
}

// Rendered: a rule with every template expanded for one symptom.
type Rendered struct {
	Rule     *Compiled
	Evidence []contract.RuleEvidence
	Fix      *contract.FixSpec
	Manual   string // the change a human makes (rule.Manual, expanded)
	Cause    string // rule.Cause (localized), expanded
	Verify   *contract.VerifySpec
	// Mitigation: the rule's mitigation, expanded; its verify (when given) is always marked Mitigation.
	Mitigation *contract.Mitigation
	// Target: the diagnosed entity (rule.Target expanded; nil = the symptom's target).
	Target *contract.Target
}

// Render expands evidence queries, fix (every string, nested Fields and Value included) and verify.
func (c *Compiled) Render(s contract.Symptom) (Rendered, error) {
	v := NewVars(s)
	out := Rendered{Rule: c}
	var errs []error
	for _, e := range c.Evidence {
		q, err := v.ExpandQuery(e.Query)
		if err != nil {
			errs = append(errs, fmt.Errorf("evidence %s: %w", e.Name, err))
		}
		e.Query = q
		out.Evidence = append(out.Evidence, e)
	}
	if c.Fix != nil {
		f, err := v.renderFix(c.localizedFix())
		if err != nil {
			errs = append(errs, fmt.Errorf("fix: %w", err))
		}
		out.Fix = &f
	}
	if c.Cause != "" {
		x, err := v.Expand(i18n.Rule(c.ID, "cause", c.Cause))
		if err != nil {
			errs = append(errs, fmt.Errorf("cause: %w", err))
		}
		out.Cause = x
	}
	if c.Manual != "" {
		m, err := v.Expand(i18n.Rule(c.ID, "manual", c.Manual))
		if err != nil {
			errs = append(errs, fmt.Errorf("manual: %w", err))
		}
		out.Manual = m
	}
	if c.Verify != nil {
		vs, err := v.RenderVerify(*c.Verify)
		if err != nil {
			errs = append(errs, fmt.Errorf("verify: %w", err))
		}
		out.Verify = &vs
	}
	if m := c.Mitigation; m != nil {
		f, err := v.renderFix(m.Fix)
		if err != nil {
			errs = append(errs, fmt.Errorf("mitigation.fix: %w", err))
		}
		why, err := v.Expand(i18n.Rule(c.ID, "mitigation.why", m.Why))
		if err != nil {
			errs = append(errs, fmt.Errorf("mitigation.why: %w", err))
		}
		out.Mitigation = &contract.Mitigation{Fix: f, Why: why}
		if m.Verify != nil {
			vs, err := v.RenderVerify(*m.Verify)
			if err != nil {
				errs = append(errs, fmt.Errorf("mitigation.verify: %w", err))
			}
			vs.Mitigation = true
			out.Mitigation.Verify = &vs
		}
	}
	if t := c.Target; t != nil {
		var terrs []error
		exp := func(s string) string {
			r, err := v.Expand(s)
			terrs = append(terrs, err)
			return r
		}
		tg := contract.Target{Kind: exp(t.Kind), Name: exp(t.Name), Namespace: exp(t.Namespace)}
		if tg.Namespace == "" {
			tg.Namespace = s.Target.Namespace
		}
		if err := errors.Join(terrs...); err != nil {
			errs = append(errs, fmt.Errorf("target: %w", err))
		} else if tg.Name != "" && tg.Name != "none" {
			out.Target = &tg
		}
	}
	return out, errors.Join(errs...)
}

func (v Vars) renderFix(f contract.FixSpec) (contract.FixSpec, error) {
	var errs []error
	exp := func(s string) string {
		r, err := v.Expand(s)
		errs = append(errs, err)
		return r
	}
	out := contract.FixSpec{Plugin: exp(f.Plugin), Op: exp(f.Op), File: exp(f.File), Path: exp(f.Path)}
	if f.Value != nil {
		val, err := v.expandAny(f.Value)
		errs = append(errs, err)
		out.Value = val
	}
	if f.Fields != nil {
		fields, err := v.expandAny(f.Fields)
		errs = append(errs, err)
		out.Fields = fields.(map[string]any)
	}
	for _, s := range f.NeedsHuman {
		out.NeedsHuman = append(out.NeedsHuman, exp(s))
	}
	return out, errors.Join(errs...)
}

// localizedFix: the rule's fix with its free-text fields (title / body of an issue draft) in the configured
// language (i18n.Rule: the rule file's own text when there is no translation).
func (c *Compiled) localizedFix() contract.FixSpec {
	f := *c.Fix
	if len(f.Fields) == 0 {
		return f
	}
	fields := make(map[string]any, len(f.Fields))
	for k, v := range f.Fields {
		if s, ok := v.(string); ok && (k == "title" || k == "body") {
			v = i18n.Rule(c.ID, "fix."+k, s)
		}
		fields[k] = v
	}
	f.Fields = fields
	return f
}
