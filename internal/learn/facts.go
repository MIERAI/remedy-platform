package learn

// Symptom evidence (Config.Evidence = EvidenceSymptom): a drafted rule may use only the facts the platform itself
// writes on the symptom — the labels with the prefix "remedy_" that the context providers set (cluster state, recent
// changes, probes, load, ...) — through literal evidence ($label_remedy_<key>, a number) and label conditions in the
// match (label.remedy_<key>, a string). The engine resolves both from the symptom without a query, so the rule runs
// live exactly as it is validated here, and it is validated offline on each case's recorded symptom (the case the
// platform saved with the outcome): no bundles, no live sources.
//
// What is judged as an "other" case differs from bundle evidence in one way: a case whose true category is unknown
// (no label, cause not verified) and whose own diagnosis named the same category, or whose truth is this category, is
// shown in the table but not counted either way — it may be an instance of the same fault the AI did not get
// verified, and treating it as a false positive would reject the rule for being right. Every other case must not
// match.

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/expr-lang/expr/ast"
	"github.com/expr-lang/expr/parser"

	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/knowledge"
	"github.com/MIERAI/remedy-platform/internal/ledger"
	"github.com/MIERAI/remedy-platform/internal/rule"
	"github.com/MIERAI/remedy-platform/internal/source/bundle"
)

// Evidence kinds of a learn run (Config.Evidence).
const (
	EvidenceBundle  = ""        // bundle queries on Dataset (the default)
	EvidenceSymptom = "symptom" // the platform's facts on the recorded symptom
)

// FactPrefix: the label prefix of the facts the platform writes on a symptom.
const FactPrefix = "remedy_"

var factQueryRe = regexp.MustCompile(`^\$label_(` + FactPrefix + `[a-z0-9_]+)$`)

// maxOthersShown: other-category cases whose facts go into the prompt (the validation table covers all of them).
const maxOthersShown = 20

// symptomPool: the admitted cases with their recorded symptoms, truths and named categories.
func symptomPool(_ context.Context, cfg Config) pool {
	pl := pool{subj: map[string]subject{}, facts: true, truth: map[string]string{}, named: map[string]string{}}
	for id, c := range cfg.Data.Cases {
		if !admitted(cfg, id, c) {
			delete(cfg.Data.Cases, id)
			continue
		}
		pl.subj[id] = subject{id: id, symptom: c.Symptom, sources: ai.SourceMap{}}
		pl.ids = append(pl.ids, id)
	}
	sort.Strings(pl.ids)
	latest := map[string]contract.Outcome{}
	for _, o := range cfg.Data.Outcomes {
		if prev, ok := latest[o.Incident]; !ok || o.At.After(prev.At) {
			latest[o.Incident] = o
		}
	}
	for id, o := range latest {
		if _, ok := pl.subj[id]; !ok {
			continue
		}
		if t, ok := knowledge.TruthOf(o); ok {
			pl.truth[id] = t
		}
		pl.named[id] = o.Category
	}
	return pl
}

// admitted: the data rule — which cases may reach the model and be evaluated: the bundle rule (always), or a data
// class the run admits (Config.AdmitDataClasses) recorded on the case by the platform instance that saved it.
func admitted(cfg Config, id string, c *contract.Case) bool {
	if bundle.Allowed(id, c.Symptom.Labels["cluster"]) == nil {
		return true
	}
	class := c.Symptom.Annotations[ledger.AnnotationDataClass]
	return class != "" && slices.Contains(cfg.AdmitDataClasses, class)
}

// checkAdmit: admission by data class names known classes and needs symptom evidence (bundles keep the bundle rule).
func checkAdmit(cfg Config) error {
	if len(cfg.AdmitDataClasses) == 0 {
		return nil
	}
	if cfg.Evidence != EvidenceSymptom {
		return fmt.Errorf("learn: admission by data class needs symptom evidence (bundle evidence keeps the bundle data rule)")
	}
	for _, c := range cfg.AdmitDataClasses {
		if !slices.Contains(ledger.DataClasses, c) {
			return fmt.Errorf("learn: data class %q: want one of %s", c, strings.Join(ledger.DataClasses, ", "))
		}
	}
	return nil
}

// notJudged: why an other case is not counted against a rule of category (symptom evidence), "" = it is.
func (pl pool) notJudged(id, category string) string {
	if !pl.facts {
		return ""
	}
	switch t := pl.truth[id]; {
	case t == category:
		return "不计：真实类别就是 " + category
	case t == "" && pl.named[id] == category:
		return "不计：真实类别未知，诊断也是 " + category
	}
	return ""
}

// factProblems: a symptom-evidence rule uses nothing but the platform's facts.
func factProblems(r *contract.Rule) []string {
	var problems []string
	for _, e := range r.Evidence {
		if e.Source != rule.SourceLiteral || !factQueryRe.MatchString(strings.TrimSpace(e.Query)) {
			problems = append(problems, fmt.Sprintf("evidence %s: source %q query %q; want source literal with query $label_%s<key> (a fact the platform writes on the symptom)",
				e.Name, e.Source, e.Query, FactPrefix))
		}
	}
	tree, err := parser.Parse(r.Match)
	if err != nil {
		return problems // rule.Compile reports it
	}
	v := &labelRefs{}
	ast.Walk(&tree.Node, v)
	for _, k := range v.keys {
		if !strings.HasPrefix(k, FactPrefix) {
			problems = append(problems, fmt.Sprintf("match: label.%s is not a platform fact; only label.%s<key> may be used", k, FactPrefix))
		}
	}
	if v.idents > len(v.keys) {
		problems = append(problems, fmt.Sprintf("match: label may only be used as label.%s<key> (a fixed key)", FactPrefix))
	}
	return problems
}

// labelRefs: the keys of label.<key> / label["<key>"] in a match expression, and every use of the identifier label.
type labelRefs struct {
	keys   []string
	idents int
}

func (v *labelRefs) Visit(n *ast.Node) {
	switch x := (*n).(type) {
	case *ast.IdentifierNode:
		if x.Value == rule.LabelEnv {
			v.idents++
		}
	case *ast.MemberNode:
		id, ok := x.Node.(*ast.IdentifierNode)
		if !ok || id.Value != rule.LabelEnv {
			return
		}
		if p, ok := x.Property.(*ast.StringNode); ok {
			v.keys = append(v.keys, p.Value)
		}
	}
}

// facts: the platform's facts on a symptom, sorted "key=value" (values sanitized, cut at 200 characters).
func facts(s contract.Symptom) []string {
	var out []string
	for k, v := range rule.NewVars(s).Labels() {
		if !strings.HasPrefix(k, FactPrefix) {
			continue
		}
		v, _ = ai.SanitizeText(v)
		out = append(out, k+"="+truncate(strings.ReplaceAll(v, "\n", " "), 200))
	}
	sort.Strings(out)
	return out
}

// confirmed: how the source cases were confirmed, for the prompt.
func confirmed(cfg Config, c Candidate) string {
	if cfg.VerifiedOnly {
		return confirmedBy(c, "a human confirmed each, and the fix verifiably removed the cause")
	}
	return "a human confirmed each"
}

func factsPrompt(cfg Config, c Candidate, layer contract.Layer, pl pool) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, `You turn repeated AI diagnoses into a deterministic diagnosis rule (rule/v1) for remedy-platform.

The AI diagnosed category %q in the %d incidents below (%s). No existing rule covers it. Draft ONE rule that matches all of these incidents and none of the other incidents of other categories.
The platform evaluates your rule itself on every incident's recorded symptom and rejects the draft otherwise.

The rule may use ONLY the facts the platform writes on the symptom: the labels whose key starts with %q (cluster state,
recent changes, probes, load, ...), listed per incident below. Nothing else is available: no metrics, no logs.

Reply with ONE JSON object only (no prose, no code fences):
{"schema":"rule/v1","id":"<lowercase-with-dashes>","category":%q,"when":{"target_kind":["k8s-workload"]},
 "evidence":[{"name":"<snake_case>","source":"literal","query":"$label_<fact key>"}, ...],
 "match":"<boolean expression over evidence names and label.<fact key> strings, e.g. pending >= 1 && label.remedy_k8s_blocked_reason == \"image_pull\">",
 "cause":"<one sentence, Chinese>","layer":%q,"excludes":["<wrong fixes, Chinese>"],
 "fix":<structured fix or null>,"priority":10}

Constraints:
- Every evidence is source "literal" with query exactly "$label_<fact key>"; its value is the fact parsed as a number
  (a fact that is not a number, or is absent, is missing, and missing evidence means no match). At least one evidence.
- String facts are compared in the match as label.<fact key> (only keys starting with %q; an absent key is "").
- Prefer few, robust conditions that still separate this category; do not key on incident-specific values (names, ids).
- If no rule can separate this category with these facts, do not force one: reply {"give_up":"<why, one or two sentences>"}.
  A human then keeps this category on the AI path.
- layer must be %s. `, c.Category, len(c.Cases), confirmed(cfg, c), FactPrefix, c.Category, layer, FactPrefix, layer)
	if layer == contract.L0NoFix {
		sb.WriteString(`L0 means no fix: "fix": null.`)
	} else {
		sb.WriteString(`A fix is required, as one allowlisted op: gitops set-resources{fields: container, limits.cpu, limits.memory, requests.cpu, requests.memory} / set-probe{fields} / set-replicas{value} for L1; issue open-issue{fields: title, body} for L3/L4. Scalars only; mark values a human must choose in "needs_human". When no allowlisted op fits, "fix": null with "manual": "<the change a human makes, Chinese>".`)
	}
	section := func(id string) {
		s := pl.subj[id].symptom
		fmt.Fprintf(&sb, "\n### %s (symptom %s, alert %s, target %s)\n", id, s.Kind, s.Labels["alertname"], s.Target.Kind)
		fs := facts(s)
		if len(fs) == 0 {
			sb.WriteString("- (no platform facts)\n")
		}
		for _, f := range fs {
			sb.WriteString("- " + f + "\n")
		}
	}
	sb.WriteString("\n\n## Incidents of this category (platform facts on the symptom)\n")
	own := map[string]bool{}
	for _, id := range c.Cases {
		own[id] = true
		section(id)
	}
	var others []string
	for _, id := range pl.ids {
		if !own[id] && pl.notJudged(id, c.Category) == "" {
			others = append(others, id)
		}
	}
	fmt.Fprintf(&sb, "\n## Other incidents (must NOT match; %d in all", len(others))
	if len(others) > maxOthersShown {
		fmt.Fprintf(&sb, ", the first %d shown", maxOthersShown)
		others = others[:maxOthersShown]
	}
	sb.WriteString(")\n")
	for _, id := range others {
		section(id)
	}
	return sb.String()
}
