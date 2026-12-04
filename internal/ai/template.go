package ai

// Fix templates (design §6.6「修法模板」): for the categories whose fix the gitops plugin can land, the model does
// not write a FixSpec. It picks one of the category's templates and fills its parameters (values only, each
// checked here); the platform builds the FixSpec, and the plugin builds the patch and dry-runs it (kustomize
// build). A template outside the category's list, an unknown parameter or a value out of range is refused.
//
//	probe_misconfiguration           set-probe       probe, container, path, port, period / timeout / threshold / delay
//	resource_limit_misconfiguration  set-resources   container, limits/requests memory / cpu
//	cpu_saturation                   set-resources   container, limits.cpu, requests.cpu
//	traffic_spike                    set-replicas    replicas
//
// Mitigation templates are chosen by the platform from the category alone (no parameters): bad_deployment /
// image_config_error → rollback when the recent-change context shows the image changed shortly before
// (CheckMitigation decides; the versions come from that record).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
)

// param: one template parameter.
type param struct {
	kind     string // quantity-cpu | quantity-mem | int | string | enum | port
	min, max int    // int
	enum     []string
	required bool
	desc     string
}

// Template: one fix template.
type Template struct {
	Name   string
	Plugin string
	Op     string
	Value  string // the parameter that becomes FixSpec.Value ("" = all go to Fields)
	Params map[string]param
	Desc   string
}

var (
	cpuQty  = regexp.MustCompile(`^([0-9]+m|[0-9]+(\.[0-9]+)?)$`)
	memQty  = regexp.MustCompile(`^[0-9]+(Ki|Mi|Gi|K|M|G)?$`)
	pathTpl = regexp.MustCompile(`^/[A-Za-z0-9/_.\-~%]*$`)
	nameTpl = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
)

func probeParams() map[string]param {
	return map[string]param{
		"probe":                 {kind: "enum", enum: []string{"liveness", "readiness", "startup"}, required: true, desc: "which probe"},
		"container":             {kind: "string", desc: "container name (default: the only one)"},
		"path":                  {kind: "path", desc: "httpGet path, e.g. /healthz"},
		"port":                  {kind: "port", desc: "httpGet port: number or port name"},
		"initial_delay_seconds": {kind: "int", min: 0, max: 600},
		"period_seconds":        {kind: "int", min: 1, max: 300},
		"timeout_seconds":       {kind: "int", min: 1, max: 60},
		"failure_threshold":     {kind: "int", min: 1, max: 30},
	}
}

// Templates: every template by name.
var Templates = map[string]Template{
	"set-probe": {Name: "set-probe", Plugin: "gitops", Op: "set-probe", Params: probeParams(),
		Desc: "change fields of one probe (only the fields given; compare with workload_spec)"},
	"set-resources": {Name: "set-resources", Plugin: "gitops", Op: "set-resources", Params: map[string]param{
		"container":                  {kind: "string", desc: "container name (default: the only one)"},
		"limits.memory":              {kind: "quantity-mem", desc: "e.g. 128Mi"},
		"requests.memory":            {kind: "quantity-mem"},
		"limits.cpu":                 {kind: "quantity-cpu", desc: "e.g. 500m or 1"},
		"requests.cpu":               {kind: "quantity-cpu"},
		"limits.ephemeral-storage":   {kind: "quantity-mem", desc: "e.g. 2Gi (evictions for local disk use)"},
		"requests.ephemeral-storage": {kind: "quantity-mem"},
	}, Desc: "set container resources (the plugin refuses more than max(10x the current value, 100m CPU / 128Mi memory / 1Gi ephemeral storage) in one step)"},
	"set-cpu": {Name: "set-cpu", Plugin: "gitops", Op: "set-resources", Params: map[string]param{
		"container":    {kind: "string"},
		"limits.cpu":   {kind: "quantity-cpu", desc: "e.g. 500m or 1"},
		"requests.cpu": {kind: "quantity-cpu"},
	}, Desc: "raise the CPU limit / request of a throttled container"},
	"restore-probe": {Name: "restore-probe", Plugin: "gitops", Op: "restore-probe", Params: map[string]param{
		"probe":     {kind: "enum", enum: []string{"liveness", "readiness", "startup"}, required: true, desc: "which probe"},
		"container": {kind: "string", desc: "container name (default: the only one)"},
	}, Desc: "put the probe back to how this environment had it before its last change (the platform finds it in the repository's history; use when a recent change rewrote the probe and the old one worked)"},
	"set-replicas": {Name: "set-replicas", Plugin: "gitops", Op: "set-replicas", Value: "replicas", Params: map[string]param{
		"replicas": {kind: "int", min: 1, max: 50, required: true, desc: "new replica count (more than now)"},
	}, Desc: "run more replicas of the workload"},
}

// FixTemplates: the templates a category's fix may use (in preference order).
var FixTemplates = map[string][]string{
	"probe_misconfiguration":          {"set-probe", "restore-probe"},
	"resource_limit_misconfiguration": {"set-resources"},
	"cpu_saturation":                  {"set-cpu"},
	"traffic_spike":                   {"set-replicas"},
}

// MitigationTemplates: the mitigation the platform adds by itself for a category (when its facts allow).
var MitigationTemplates = map[string]string{
	"bad_deployment":     "rollback",
	"image_config_error": "rollback",
}

// ManualCategories: categories without any automatic fix or mitigation — the change is a human's. The model's fix /
// mitigation for them is ignored and the diagnosis says what a human does (ManualAction).
var ManualCategories = map[string]bool{
	"auth_credential_failure": true,
}

// ManualAction: the human action of a manual category ("" = not manual).
func ManualAction(category string) string {
	switch category {
	case "auth_credential_failure":
		return i18n.T("manual.auth-credential")
	}
	return ""
}

// HasTemplates: the category's fix is chosen from templates.
func HasTemplates(category string) bool { return len(FixTemplates[category]) > 0 }

// fixChoice: what the model writes as "fix" — a template choice, or (older prompts, other plugins) a FixSpec.
type fixChoice struct {
	Template string         `json:"template"`
	Params   map[string]any `json:"params"`
	// legacy FixSpec fields
	Plugin     string         `json:"plugin"`
	Op         string         `json:"op"`
	Path       string         `json:"path"`
	Value      any            `json:"value"`
	Fields     map[string]any `json:"fields"`
	NeedsHuman []string       `json:"needs_human"`
}

// FixFromReply turns the model's "fix" into a FixSpec for the conclusion: template categories through their
// templates (a legacy {plugin,op,fields} naming a template op is read as that template), others through the
// allowlist (ValidateFix). nil, nil = no fix given.
func FixFromReply(raw json.RawMessage, c *contract.Conclusion) (*contract.FixSpec, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var fc fixChoice
	if err := json.Unmarshal(raw, &fc); err != nil {
		return nil, fmt.Errorf("fix is not an object: %v", err)
	}
	if ManualCategories[c.Category] {
		return nil, nil // no automatic fix (the diagnosis carries the manual action)
	}
	if !HasTemplates(c.Category) {
		if fc.Template != "" {
			return nil, fmt.Errorf("category %s has no fix templates", c.Category)
		}
		return ValidateFix(contract.FixSpec{Plugin: fc.Plugin, Op: fc.Op, Path: fc.Path, Value: fc.Value, Fields: fc.Fields, NeedsHuman: fc.NeedsHuman}, c.Layer)
	}
	name, params := fc.Template, fc.Params
	if name == "" { // legacy form: map the op onto the category's template
		for _, t := range FixTemplates[c.Category] {
			if Templates[t].Plugin == fc.Plugin && Templates[t].Op == fc.Op {
				name = t
			}
		}
		if name == "" {
			return nil, fmt.Errorf("category %s takes a fix template (%s), not %s/%s", c.Category, strings.Join(FixTemplates[c.Category], ", "), fc.Plugin, fc.Op)
		}
		params = map[string]any{}
		for k, v := range fc.Fields {
			params[k] = v
		}
		if t := Templates[name]; t.Value != "" && fc.Value != nil {
			params[t.Value] = fc.Value
		}
	}
	return BuildFix(c.Category, name, params)
}

// BuildFix: a template with its parameters → a FixSpec (the platform's, not the model's).
func BuildFix(category, name string, params map[string]any) (*contract.FixSpec, error) {
	ok := false
	for _, t := range FixTemplates[category] {
		ok = ok || t == name
	}
	if !ok {
		return nil, fmt.Errorf("template %q is not a fix of category %s (allowed: %s)", name, category, strings.Join(FixTemplates[category], ", "))
	}
	t := Templates[name]
	f := &contract.FixSpec{Plugin: t.Plugin, Op: t.Op, Fields: map[string]any{}}
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := params[k]
		if v == nil {
			continue
		}
		p, ok := t.Params[k]
		if !ok {
			return nil, fmt.Errorf("template %s has no parameter %q (has: %s)", name, k, strings.Join(paramNames(t), ", "))
		}
		val, err := p.check(k, v)
		if err != nil {
			return nil, fmt.Errorf("template %s: %w", name, err)
		}
		if k == t.Value {
			f.Value = val
		} else {
			f.Fields[k] = val
		}
	}
	for k, p := range t.Params {
		if p.required && params[k] == nil {
			return nil, fmt.Errorf("template %s needs parameter %s", name, k)
		}
	}
	if f.Value == nil && len(f.Fields) == 0 {
		return nil, fmt.Errorf("template %s: no parameter given", name)
	}
	changes := 0
	for k := range f.Fields {
		if k != "container" && k != "probe" {
			changes++
		}
	}
	if f.Value == nil && changes == 0 && t.Op != "restore-probe" { // restore-probe takes its values from the history
		return nil, fmt.Errorf("template %s: name at least one value to change (not only container / probe)", name)
	}
	if len(f.Fields) == 0 {
		f.Fields = nil
	}
	return f, nil
}

func paramNames(t Template) []string {
	out := make([]string, 0, len(t.Params))
	for k := range t.Params {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (p param) check(k string, v any) (any, error) {
	str := func() (string, bool) {
		switch x := v.(type) {
		case string:
			return strings.TrimSpace(x), true
		case float64:
			return strconv.FormatFloat(x, 'f', -1, 64), true
		}
		return "", false
	}
	switch p.kind {
	case "quantity-cpu":
		s, ok := str()
		if !ok || !cpuQty.MatchString(s) {
			return nil, fmt.Errorf("%s = %v is not a CPU quantity (500m, 1, 1.5)", k, v)
		}
		return s, nil
	case "quantity-mem":
		s, ok := str()
		if !ok || !memQty.MatchString(s) {
			return nil, fmt.Errorf("%s = %v is not a memory quantity (128Mi, 1Gi)", k, v)
		}
		return s, nil
	case "int":
		var n float64
		switch x := v.(type) {
		case float64:
			n = x
		case string:
			f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
			if err != nil {
				return nil, fmt.Errorf("%s = %q is not an integer", k, x)
			}
			n = f
		default:
			return nil, fmt.Errorf("%s = %v is not an integer", k, v)
		}
		if n != float64(int(n)) || int(n) < p.min || int(n) > p.max {
			return nil, fmt.Errorf("%s = %v: an integer %d..%d", k, v, p.min, p.max)
		}
		return float64(int(n)), nil
	case "enum":
		s, _ := str()
		s = strings.TrimSuffix(strings.ToLower(s), "probe")
		for _, e := range p.enum {
			if s == e {
				return s, nil
			}
		}
		return nil, fmt.Errorf("%s = %v (one of %s)", k, v, strings.Join(p.enum, ", "))
	case "path":
		s, ok := str()
		if !ok || !pathTpl.MatchString(s) || len(s) > 200 {
			return nil, fmt.Errorf("%s = %v is not a URL path", k, v)
		}
		return s, nil
	case "port":
		if f, ok := v.(float64); ok {
			if f != float64(int(f)) || f < 1 || f > 65535 {
				return nil, fmt.Errorf("%s = %v is not a port", k, v)
			}
			return f, nil
		}
		s, ok := str()
		if !ok || (!nameTpl.MatchString(s) && !isNumber(s)) || len(s) > 15 {
			return nil, fmt.Errorf("%s = %v is not a port number or name", k, v)
		}
		return s, nil
	default: // string
		s, ok := str()
		if !ok || !nameTpl.MatchString(s) {
			return nil, fmt.Errorf("%s = %v is not a name", k, v)
		}
		return s, nil
	}
}

func isNumber(s string) bool {
	_, err := strconv.Atoi(s)
	return err == nil
}

// templatePrompt: the FIX TEMPLATES section of the system prompt.
func templatePrompt() string {
	var b strings.Builder
	b.WriteString(`FIX TEMPLATES — for these categories "fix" is a template choice, never a raw change:
  "fix": {"template":"<name>","params":{...}}   (only the parameters you want to set; the platform builds and checks the change)
`)
	cats := make([]string, 0, len(FixTemplates))
	for c := range FixTemplates {
		cats = append(cats, c)
	}
	sort.Strings(cats)
	for _, c := range cats {
		for _, n := range FixTemplates[c] {
			t := Templates[n]
			var ps []string
			for _, k := range paramNames(t) {
				p := t.Params[k]
				d := k
				if p.required {
					d += "*"
				}
				switch p.kind {
				case "int":
					d += fmt.Sprintf("(%d..%d)", p.min, p.max)
				case "enum":
					d += "(" + strings.Join(p.enum, "|") + ")"
				}
				ps = append(ps, d)
			}
			fmt.Fprintf(&b, "  %-32s %-14s %s — %s\n", c, n, strings.Join(ps, ", "), t.Desc)
		}
	}
	b.WriteString(`  (* = required.) Read the current values in the doc "workload_spec" (the target as its gitops repo deploys it) and
  choose values that remove the cause you concluded: e.g. a liveness probe on a path the app does not serve → the
  path the readiness probe uses; a memory limit below what the process needs → a limit with headroom. Set only what
  your evidence supports. Example: {"template":"set-probe","params":{"probe":"liveness","path":"/healthz"}}
`)
	return b.String()
}

// FixTurnPrompt: the extra turn asking for the fix of an accepted conclusion that came without a usable one.
func FixTurnPrompt(turn int, c *contract.Conclusion, problem string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "\n[turn %d] your conclusion was accepted: category %s (%s): %s\n", turn, c.Category, c.Layer, truncate(c.Cause, 300))
	if problem != "" {
		fmt.Fprintf(&b, "but the fix could not be used: %s\n", problem)
	} else {
		b.WriteString("but it came without a fix.\n")
	}
	fmt.Fprintf(&b, "\n## Now\nChoose the fix for this category from its templates (%s); see FIX TEMPLATES and the doc workload_spec. "+
		"Reply with ONE JSON object: {\"fix\":{\"template\":\"...\",\"params\":{...}}} — or {\"fix\":null,\"reason\":\"...\"} when no template fits.\n",
		strings.Join(FixTemplates[c.Category], ", "))
	return b.String()
}

// ReviseTurnPrompt: the one turn after the fixer plugin refused a change built from a template.
func ReviseTurnPrompt(c *contract.Conclusion, track string, change contract.FixSpec, refusal string) string {
	var b strings.Builder
	what := "fix"
	if track == contract.TrackMitigation {
		what = "mitigation"
	}
	cb, _ := json.Marshal(change)
	fmt.Fprintf(&b, "\n## The platform could not land your %s\nconclusion: %s (%s): %s\nchange tried: %s\n", what, c.Category, c.Layer, truncate(c.Cause, 300), cb)
	fmt.Fprintf(&b, "\n## Now\nThe change was REFUSED by the plugin that writes it (reason in the DATA block above). You get ONE more try: "+
		"choose values that satisfy the stated bound (e.g. a step at most as large as the bound allows; the next step can follow later) — "+
		"or give up. Reply with ONE JSON object: {\"%s\":{\"template\":\"...\",\"params\":{...}}} or {\"%s\":null,\"reason\":\"...\"}.\n", what, what)
	return b.String()
}

// PlatformMitigation: the mitigation the platform adds for a category when the model gave none and the platform's
// own facts allow it (MitigationTemplates; a rollback needs the recent-change record). nil = none.
func PlatformMitigation(c *contract.Conclusion, s contract.Symptom) *contract.Mitigation {
	op := MitigationTemplates[c.Category]
	if op == "" || c.Layer == contract.L0NoFix || ManualCategories[c.Category] {
		return nil
	}
	m, err := CheckMitigation(contract.FixSpec{Plugin: "gitops", Op: op, Fields: map[string]any{}}, c.Layer, s)
	if err != nil {
		return nil
	}
	m.Why = strings.TrimSpace(m.Why + i18n.T("tpl.mit-added", c.Category))
	return m
}

// Revise: one model call after the fixer plugin refused a change of this diagnosis (design §6.6「插件拒绝」). The
// model sees the incident, its conclusion, the change and the refusal, and may name new template parameters (fix)
// or a new mitigation within the stated bounds. The result is built and checked like the original; nil, nil =
// the model gave up. Never called twice for one change: the caller hands the incident to a human after that.
func (d *Diagnoser) Revise(ctx context.Context, s contract.Symptom, diag contract.Diagnosis, track string, refusal string) (*contract.FixSpec, *contract.Mitigation, error) {
	c := diag.Conclusion
	if c == nil {
		return nil, nil, errors.New("no conclusion")
	}
	var change contract.FixSpec
	switch {
	case track == contract.TrackMitigation && diag.Mitigation != nil:
		change = diag.Mitigation.Fix
		if change.Op == "rollback" {
			return nil, nil, errors.New("a rollback has no parameters to revise")
		}
	case track == "" && diag.Fix != nil:
		change = *diag.Fix
	default:
		return nil, nil, errors.New("nothing to revise")
	}
	st := &runState{d: d, s: s, nonce: nonce(), run: &Run{Recorded: map[string]contract.Recorded{}}, allowed: map[string]bool{}}
	for _, a := range d.Allowed {
		st.allowed[a] = true
	}
	maxTurns, maxQ := d.MaxTurns, d.MaxQueries
	if maxTurns == 0 {
		maxTurns = 10
	}
	if maxQ == 0 {
		maxQ = 16
	}
	st.system = systemPrompt(maxTurns, maxQ, d.Allowed, d.Sources)
	st.header = st.renderIncident()
	prompt := st.header + "\n## The plugin's refusal\n" + st.wrap("refusal", refusal) + ReviseTurnPrompt(c, track, change, refusal)
	text, err := st.complete(ctx, prompt)
	if err != nil {
		return nil, nil, err
	}
	var r struct {
		Fix        json.RawMessage   `json:"fix"`
		Mitigation *contract.FixSpec `json:"mitigation"`
		Reason     string            `json:"reason"`
	}
	i := strings.Index(text, "{")
	if i < 0 {
		return nil, nil, errors.New("no JSON object in the revision")
	}
	if err := json.NewDecoder(strings.NewReader(text[i:])).Decode(&r); err != nil {
		return nil, nil, fmt.Errorf("revision: %v", err)
	}
	if track == contract.TrackMitigation {
		if r.Mitigation == nil {
			return nil, nil, nil
		}
		m, err := CheckMitigation(*r.Mitigation, c.Layer, s)
		return nil, m, err
	}
	f, err := FixFromReply(r.Fix, c)
	return f, nil, err
}

// Drift facts the kube_state context writes (kubestate.LabelDrift*; not imported: ai does not depend on context
// providers).
const (
	labelDrift     = "remedy_k8s_drift"
	labelDriftKind = "remedy_k8s_drift_kind"
	labelDriftName = "remedy_k8s_drift_name"
)

// PlatformFix: the fix of a category the platform builds from its own facts, never from the model's parameters:
// config_drift → gitops resync of the one object the drift check found (design §6.16). nil when the facts do not
// name exactly one object.
func PlatformFix(c *contract.Conclusion, s contract.Symptom) *contract.FixSpec {
	if c == nil || c.Category != "config_drift" {
		return nil
	}
	l := s.Target.Labels
	if l[labelDrift] != "1" || l[labelDriftKind] == "" || l[labelDriftName] == "" {
		return nil
	}
	return &contract.FixSpec{Plugin: "gitops", Op: "resync", Fields: map[string]any{"kind": l[labelDriftKind], "name": l[labelDriftName]}}
}

// PlatformTarget: the entity a platform-built fix acts on (resync: the drifted object), recorded as the diagnosis's
// target; nil when it is the symptom's target or unknown.
func PlatformTarget(f *contract.FixSpec, s contract.Symptom) *contract.Target {
	if f == nil || f.Op != "resync" {
		return nil
	}
	kind, _ := f.Fields["kind"].(string)
	name, _ := f.Fields["name"].(string)
	if name == "" || name == s.Target.Name {
		return nil
	}
	return &contract.Target{Kind: kind, Name: name, Namespace: s.Target.Namespace}
}
