package runbook

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/obsgap"
)

// DefaultMin: incidents of one signature before a runbook is drafted.
const DefaultMin = 2

// DefaultEnvSuffixes: namespace suffixes that name an environment (<app>-<env>), stripped for the signature.
var DefaultEnvSuffixes = []string{"dev", "staging", "stg", "prod", "production", "test", "qa", "lab", "zoo", "zoob"}

// Signature: what makes incidents "the same kind": the category plus the workload with its environment stripped.
type Signature struct {
	Category string
	App      string // namespace without the environment suffix
	Workload string
}

// Slug: the runbook's file name (without .md).
func (s Signature) Slug() string {
	clean := regexp.MustCompile(`[^a-z0-9]+`)
	part := func(x string) string { return strings.Trim(clean.ReplaceAllString(strings.ToLower(x), "-"), "-") }
	w := part(s.Workload)
	if s.App != "" && s.App != s.Workload {
		w = part(s.App) + "-" + w
	}
	return part(s.Category) + "--" + w
}

// Grouper: records → signatures.
type Grouper struct {
	EnvSuffixes []string // nil = DefaultEnvSuffixes
	Min         int      // 0 = DefaultMin
}

func (g Grouper) app(ns string) string {
	sfx := g.EnvSuffixes
	if sfx == nil {
		sfx = DefaultEnvSuffixes
	}
	for _, e := range sfx {
		if strings.HasSuffix(ns, "-"+e) {
			return strings.TrimSuffix(ns, "-"+e)
		}
	}
	return ns
}

// Category: the category a record counts under — a human's correction first, then the diagnosis.
func Category(r Record) string {
	inc := r.Incident
	if o := inc.Outcome; o != nil && o.Human == "incorrect" && o.Actual != "" {
		return o.Actual
	}
	if d := inc.Diagnosis; d != nil && d.Conclusion != nil {
		return d.Conclusion.Category
	}
	return ""
}

// Of: the signature of a record (ok false: no category or no workload).
func (g Grouper) Of(r Record) (Signature, bool) {
	cat := Category(r)
	t := r.Incident.Symptom.Target
	if cat == "" || cat == "unknown" || t.Name == "" || r.Incident.Symptom.Source == "obsgap" || r.Incident.Symptom.Source == "horizontal-scan" {
		return Signature{}, false
	}
	return Signature{Category: cat, App: g.app(t.Namespace), Workload: t.Name}, true
}

// Group: signatures with at least Min records (sorted by slug), each group sorted by start time.
func (g Grouper) Group(rs []Record) map[Signature][]Record {
	min := g.Min
	if min <= 0 {
		min = DefaultMin
	}
	all := map[Signature][]Record{}
	for _, r := range rs {
		if s, ok := g.Of(r); ok {
			all[s] = append(all[s], r)
		}
	}
	for s, xs := range all {
		if len(xs) < min {
			delete(all, s)
			continue
		}
		sort.Slice(xs, func(i, j int) bool {
			a, b := xs[i].Incident.Symptom.StartsAt, xs[j].Incident.Symptom.StartsAt
			if !a.Equal(b) {
				return a.Before(b)
			}
			return xs[i].Incident.ID < xs[j].Incident.ID
		})
	}
	return all
}

// Prose: an optional model-written summary (a few sentences) from the deterministic facts.
type Prose func(ctx context.Context, facts string) (text, model string, err error)

// Markers around the generated part; anything outside them is the humans' and is kept on update.
const (
	BeginMarker = "<!-- remedy:begin (generated from incidents; edits inside are replaced on the next update) -->"
	EndMarker   = "<!-- remedy:end -->"
)

// The model's paragraph is marked: a draft that differs only there is not a change (the model is not
// deterministic; the facts are).
const (
	proseBegin = "<!-- remedy:prose -->"
	proseEnd   = "<!-- remedy:prose-end -->"
)

// StripProse: the text without the model's paragraph.
func StripProse(s string) string {
	for {
		i := strings.Index(s, proseBegin)
		j := strings.Index(s, proseEnd)
		if i < 0 || j < i {
			return s
		}
		s = s[:i] + strings.TrimPrefix(s[j+len(proseEnd):], "\n")
	}
}

// Draft: one runbook.
type Draft struct {
	Signature Signature
	Slug      string
	Records   []Record
	Body      string // the generated block, markers included
}

type counter map[string]int

func (c counter) add(k string) {
	if k != "" {
		c[k]++
	}
}

func (c counter) list() []string {
	ks := make([]string, 0, len(c))
	for k := range c {
		ks = append(ks, k)
	}
	sort.Slice(ks, func(i, j int) bool {
		if c[ks[i]] != c[ks[j]] {
			return c[ks[i]] > c[ks[j]]
		}
		return ks[i] < ks[j]
	})
	return ks
}

// generalize: the group's namespaces → a placeholder, so queries read as steps.
func generalize(q string, nss ...string) string {
	for _, ns := range nss {
		if ns != "" {
			q = strings.ReplaceAll(q, `"`+ns+`"`, `"<namespace>"`)
		}
	}
	return q
}

func layerOf(r Record) string {
	if d := r.Incident.Diagnosis; d != nil && d.Conclusion != nil {
		return string(d.Conclusion.Layer)
	}
	return ""
}

func diagnoser(r Record) string {
	d := r.Incident.Diagnosis
	switch {
	case d == nil:
		return "—"
	case d.By == "ai" || d.Model != "":
		return "AI " + d.Model
	case d.By == "rule":
		return i18n.T("rb.by.rule", d.Rule)
	case d.By != "":
		return d.By
	}
	return "—"
}

func outcomeOf(r Record) string {
	inc := r.Incident
	if o := inc.Outcome; o != nil {
		s := o.State
		if o.Human != "" {
			s += i18n.T("rb.human", o.Human)
			if o.Actual != "" {
				s += i18n.T("rb.actual", o.Actual)
			}
		}
		return s
	}
	return inc.State
}

// Build drafts the runbook of one group. prose may be nil.
func Build(ctx context.Context, sig Signature, rs []Record, prose Prose) (Draft, error) {
	d := Draft{Signature: sig, Slug: sig.Slug(), Records: rs}
	alerts, kinds, envs := counter{}, counter{}, counter{}
	labelVals := map[string]map[string]bool{}
	queries := counter{}
	queryNote := map[string]string{}
	hyps := counter{}
	excl := counter{}
	cats := counter{}
	fixes, verifies := counter{}, counter{}
	gapKinds, gapFixes, gapFixed, suggestions := counter{}, counter{}, counter{}, counter{}
	var gapRows []Record
	var nss []string
	for _, r := range rs {
		nss = append(nss, r.Incident.Symptom.Target.Namespace)
		if r.Gap != nil {
			nss = append(nss, r.Gap.Verdict.Namespace)
		}
	}
	for _, r := range rs {
		s := r.Incident.Symptom
		alerts.add(s.Labels["alertname"])
		kinds.add(s.Kind)
		envs.add(s.Target.Namespace)
		for k, v := range s.Labels {
			if k == "alertname" || k == "namespace" {
				continue
			}
			if labelVals[k] == nil {
				labelVals[k] = map[string]bool{}
			}
			labelVals[k][v] = true
		}
		if dg := r.Incident.Diagnosis; dg != nil {
			if dg.Conclusion != nil {
				cats.add(dg.Conclusion.Category + "（" + diagnoser(r) + "）")
			}
			for _, h := range dg.Hypotheses {
				if !h.Accepted {
					continue
				}
				hyps.add(oneLine(h.Statement, 220))
				for _, c := range h.Claims {
					if c.Rechecked && c.Holds {
						q := generalize(c.Evidence.Query, nss...)
						queries.add(q)
						if c.Expect != "" {
							queryNote[q] = i18n.T("rb.expect", c.Expect)
						}
					}
				}
			}
			for _, x := range dg.Excludes {
				excl.add(oneLine(x, 200))
			}
			if dg.Fix != nil {
				fixes.add(fixText(*dg.Fix))
			}
			if dg.Verify != nil {
				verifies.add(i18n.T("rb.verify", generalize(dg.Verify.Query, nss...), dg.Verify.Expect, dg.Verify.Within, orDefault(dg.Verify.Hold, "1h")))
			}
		}
		if p := r.Incident.Proposal; p != nil {
			fixes.add(i18n.T("rb.proposal", fixText(p.Change), p.ID))
		}
		if g := r.Gap; g != nil {
			gapRows = append(gapRows, r)
			gapKinds.add(obsgap.KindText[g.Verdict.Kind] + "（`" + g.Verdict.Kind + "`）")
			if g.Fixed != "" {
				gapFixed.add(g.Fixed)
			}
			if g.Fix != nil {
				gapFixes.add(obsgap.FixText(*g))
			}
			if g.Verify != nil {
				verifies.add(i18n.T("rb.verify", g.Verify.Query, g.Verify.Expect, g.Verify.Within, g.Verify.Hold))
			}
			suggestions.add(g.Verdict.Suggestion)
		}
	}

	first, last := rs[0].Incident.Symptom.StartsAt, rs[len(rs)-1].Incident.Symptom.StartsAt
	title := i18n.T("rb.title", orDefault(sig.App, "—"), sig.Workload, sig.Category)
	if a := alerts.list(); len(a) > 0 {
		title += i18n.T("rb.title.alerts", strings.Join(a, "、"))
	}
	var b strings.Builder
	b.WriteString(BeginMarker + "\n")
	b.WriteString(i18n.T("rb.h1", title))
	b.WriteString(i18n.T("rb.intro",
		len(rs), sig.Category, orDefault(sig.App, "—"), sig.Workload, first.UTC().Format("2006-01-02"), last.UTC().Format("2006-01-02")))

	facts := factsText(sig, rs, alerts, envs, gapKinds, gapFixed, gapFixes)
	b.WriteString(i18n.T("rb.h.summary"))
	b.WriteString(facts + "\n")
	if prose != nil {
		if txt, model, err := prose(ctx, facts); err == nil && strings.TrimSpace(txt) != "" {
			fmt.Fprintf(&b, "%s\n\n%s\n\n%s\n%s\n", proseBegin, strings.TrimSpace(txt), i18n.T("rb.prose", model), proseEnd)
		}
	}

	b.WriteString(i18n.T("rb.h.symptom"))
	if a := alerts.list(); len(a) > 0 {
		b.WriteString(i18n.T("rb.alerts", withCounts(alerts)))
	}
	b.WriteString(i18n.T("rb.kinds", withCounts(kinds)))
	b.WriteString(i18n.T("rb.envs", withCounts(envs)))
	var common, varying []string
	keys := make([]string, 0, len(labelVals))
	for k := range labelVals {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		vs := sortedKeys(labelVals[k])
		if len(vs) == 1 {
			common = append(common, k+"="+vs[0])
		} else {
			varying = append(varying, k+"="+strings.Join(vs, " | "))
		}
	}
	if len(common) > 0 {
		b.WriteString(i18n.T("rb.common", strings.Join(common, ", ")))
	}
	if len(varying) > 0 {
		b.WriteString(i18n.T("rb.varying", strings.Join(varying, "`; `")))
	}

	b.WriteString(i18n.T("rb.h.queries"))
	if len(gapRows) > 0 {
		b.WriteString(i18n.T("rb.gap-checks"))
		seen := map[string]bool{}
		n := 0
		for _, r := range gapRows {
			for _, e := range append(append([]contract.Evidence{}, r.Gap.Verdict.Evidence...), r.Gap.Evidence...) {
				q := generalize(e.Query, nss...)
				if seen[e.Name+q] {
					continue
				}
				seen[e.Name+q] = true
				n++
				b.WriteString(i18n.T("rb.gap-item", n, e.Name, q))
			}
		}
		b.WriteString("\n")
	}
	if qs := queries.list(); len(qs) > 0 {
		b.WriteString(i18n.T("rb.held-queries"))
		for i, q := range qs {
			if i == 12 {
				b.WriteString(i18n.T("rb.more", len(qs)-12))
				break
			}
			note := ""
			if queryNote[q] != "" {
				note = i18n.T("sep.list2") + queryNote[q]
			}
			b.WriteString(i18n.T("rb.query-item", q, queries[q], note))
		}
	} else if len(gapRows) == 0 {
		b.WriteString(i18n.T("rb.no-queries"))
	}

	b.WriteString(i18n.T("rb.h.steps"))
	if len(gapRows) > 0 {
		b.WriteString(i18n.T("rb.sli-steps"))
		b.WriteString(i18n.T("rb.gap-results", withCounts(gapKinds)))
	}
	if hs := hyps.list(); len(hs) > 0 {
		if len(gapRows) > 0 {
			b.WriteString(i18n.T("rb.ai-said"))
		} else {
			b.WriteString(i18n.T("rb.hyps"))
		}
		for i, h := range hs {
			if i == 6 {
				break
			}
			b.WriteString(i18n.T("rb.times", h, hyps[h]))
		}
	}
	if es := excl.list(); len(es) > 0 {
		if len(gapRows) > 0 {
			b.WriteString(i18n.T("rb.ai-excluded"))
		} else {
			b.WriteString(i18n.T("rb.excluded"))
		}
		for i, e := range es {
			if i == 6 {
				break
			}
			fmt.Fprintf(&b, "- %s\n", e)
		}
	}

	b.WriteString(i18n.T("rb.h.fix"))
	wrote := false
	for _, f := range gapFixes.list() {
		b.WriteString(i18n.T("rb.fix.def", f))
		wrote = true
	}
	for _, f := range gapFixed.list() {
		b.WriteString(i18n.T("rb.fix.now", f))
		wrote = true
	}
	for _, s := range suggestions.list() {
		b.WriteString(i18n.T("rb.fix.app", s))
		wrote = true
	}
	for _, f := range fixes.list() {
		b.WriteString(i18n.T("rb.fix.diag", f, fixes[f]))
		wrote = true
	}
	if !wrote {
		b.WriteString(i18n.T("rb.fix.none", sig.Category, layerOf(rs[0])))
	}

	b.WriteString(i18n.T("rb.h.verify"))
	if vs := verifies.list(); len(vs) > 0 {
		for _, v := range vs {
			fmt.Fprintf(&b, "- %s\n", v)
		}
	} else {
		b.WriteString(i18n.T("rb.verify.default"))
	}

	b.WriteString(i18n.T("rb.h.incidents"))
	for _, r := range rs {
		inc := r.Incident
		cat := ""
		if dg := inc.Diagnosis; dg != nil && dg.Conclusion != nil {
			cat = dg.Conclusion.Category
			if dg.Conclusion.Confidence > 0 {
				cat += i18n.T("rep.paren", fmt.Sprintf("%.2f", dg.Conclusion.Confidence))
			}
		}
		if r.Gap != nil {
			cat += i18n.T("rb.check", r.Gap.Verdict.Kind)
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s |\n", inc.ID, inc.Symptom.StartsAt.UTC().Format("2006-01-02 15:04"),
			orDefault(inc.Symptom.Target.Namespace, "—"), diagnoser(r), cat, outcomeOf(r))
	}
	b.WriteString(i18n.T("rb.where"))
	b.WriteString(EndMarker + "\n")
	d.Body = b.String()
	return d, nil
}

func factsText(sig Signature, rs []Record, alerts, envs, gapKinds, gapFixed, gapFixes counter) string {
	var parts []string
	parts = append(parts, i18n.T("rb.facts.n", len(rs), orDefault(sig.App, "—"), sig.Workload, strings.Join(envs.list(), ", ")))
	if a := alerts.list(); len(a) > 0 {
		parts = append(parts, i18n.T("rb.facts.alerts", strings.Join(a, ", ")))
	}
	parts = append(parts, i18n.T("rb.facts.cat", sig.Category))
	if len(gapKinds) > 0 {
		parts = append(parts, i18n.T("rb.facts.checks", withCounts(gapKinds)))
	}
	for _, f := range gapFixed.list() {
		parts = append(parts, i18n.T("rb.facts.now", f))
	}
	for _, f := range gapFixes.list() {
		parts = append(parts, i18n.T("rb.facts.change", f))
	}
	return strings.TrimSpace(strings.Join(parts, ""))
}

func withCounts(c counter) string {
	var out []string
	for _, k := range c.list() {
		out = append(out, fmt.Sprintf("%s ×%d", k, c[k]))
	}
	return strings.Join(out, "，")
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func fixText(f contract.FixSpec) string {
	s := f.Plugin + "/" + f.Op
	if f.File != "" {
		s += " " + f.File
	}
	if f.Path != "" {
		s += " " + f.Path
	}
	if f.Value != nil {
		s += fmt.Sprintf(" = %v", f.Value)
	}
	var ks []string
	for k := range f.Fields {
		if k == "remedy_proposal" || k == "remedy_track" {
			continue
		}
		ks = append(ks, k)
	}
	sort.Strings(ks)
	for _, k := range ks {
		s += fmt.Sprintf(" %s=%v", k, f.Fields[k])
	}
	return s
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		s = string(r[:n]) + "…"
	}
	return s
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

// Merge: the file with its generated block replaced by body (anything outside the markers is kept). A file
// without markers gets the block appended after its content; an empty file is just the block.
func Merge(existing, body string) string {
	if strings.TrimSpace(existing) == "" {
		return body
	}
	i := strings.Index(existing, BeginMarker)
	j := strings.Index(existing, EndMarker)
	if i < 0 || j < i {
		return strings.TrimRight(existing, "\n") + "\n\n" + body
	}
	end := j + len(EndMarker)
	if end < len(existing) && existing[end] == '\n' {
		end++
	}
	return existing[:i] + body + existing[end:]
}
