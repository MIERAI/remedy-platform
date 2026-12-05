package server

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// RunSource: where the reporter finds the AI run of a symptom (AIFallback).
type RunSource interface {
	Take(symptomID string) *ai.Run
}

// MarkdownReporter writes one Chinese Markdown report per incident to Dir/<date>/<incident>.md, plus
// the AI run (queries, results, replies) as <incident>.ai.json when the AI diagnosed it.
type MarkdownReporter struct {
	Dir  string
	Runs RunSource // optional
}

var _ Reporter = (*MarkdownReporter)(nil)

func (m *MarkdownReporter) path(inc port.Incident) string {
	day := inc.CreatedAt
	if day.IsZero() {
		day = inc.Symptom.StartsAt
	}
	return filepath.Join(m.Dir, day.UTC().Format("2006-01-02"), inc.ID+".md")
}

func (m *MarkdownReporter) Report(_ context.Context, inc port.Incident) (string, error) {
	p := m.path(inc)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return "", err
	}
	var run *ai.Run
	if m.Runs != nil {
		run = m.Runs.Take(inc.Symptom.ID)
	}
	if run != nil {
		js, err := json.MarshalIndent(run, "", "  ")
		if err == nil {
			err = os.WriteFile(strings.TrimSuffix(p, ".md")+".ai.json", append(js, '\n'), 0o644)
		}
		if err != nil {
			return "", err
		}
	}
	// the incident itself (symptom, diagnosis, outcome) for tools that read reports later (remedy runbook)
	if js, err := json.MarshalIndent(inc, "", "  "); err == nil {
		if err := os.WriteFile(strings.TrimSuffix(p, ".md")+".incident.json", append(js, '\n'), 0o644); err != nil {
			return "", err
		}
	}
	return p, os.WriteFile(p, []byte(RenderReport(inc, run)), 0o644)
}

func (m *MarkdownReporter) Closed(_ context.Context, inc port.Incident, at time.Time, note string) error {
	f, err := os.OpenFile(m.path(inc), os.O_APPEND|os.O_WRONLY, 0o644)
	if os.IsNotExist(err) {
		return nil // the report was never written (e.g. reports directory changed)
	}
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = fmt.Fprint(f, i18n.T("rep.followup", at.UTC().Format(time.RFC3339), note))
	return err
}

// refusedByPlugin: whether a report-only reason is a fixer plugin's refusal (server.propose writes those).
func refusedByPlugin(reason string) bool {
	return strings.HasPrefix(reason, i18n.T("srv.plugin-refused")) || strings.HasPrefix(reason, i18n.T("srv.plugin-refused-again"))
}

// RenderReport: the report of one incident — report-only mode, or (PR mode with reports) an incident that ended
// report-only on the way.
func RenderReport(inc port.Incident, run *ai.Run) string {
	var b strings.Builder
	s := inc.Symptom
	d := inc.Diagnosis
	b.WriteString(i18n.T("rep.title", inc.ID))

	b.WriteString(i18n.T("rep.h.symptom"))
	b.WriteString(i18n.T("rep.kind", s.Kind))
	b.WriteString(i18n.T("rep.target", targetText(s.Target)))
	if s.Summary != "" {
		b.WriteString(i18n.T("rep.summary", s.Summary))
	}
	b.WriteString(i18n.T("rep.start", s.StartsAt.UTC().Format(time.RFC3339)))
	b.WriteString(i18n.T("rep.source", orDash(s.Source), s.ID, s.Fingerprint))
	if len(s.Labels) > 0 {
		keys := make([]string, 0, len(s.Labels))
		for k := range s.Labels {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var parts []string
		for _, k := range keys {
			parts = append(parts, k+"="+s.Labels[k])
		}
		b.WriteString(i18n.T("rep.labels", strings.Join(parts, ", ")))
	}

	b.WriteString(i18n.T("rep.h.conclusion"))
	switch {
	case d == nil:
		b.WriteString(i18n.T("rep.no-diagnosis"))
	case d.Conclusion == nil:
		b.WriteString(i18n.T("rep.no-conclusion", byText(d), orDash(d.Reason)))
	default:
		c := d.Conclusion
		b.WriteString(i18n.T("rep.by", byText(d)))
		b.WriteString(i18n.T("rep.cause", c.Cause))
		b.WriteString(i18n.T("rep.category", c.Category, layerText(c.Layer)))
		if d.Target != nil { // the entity the cause is in, when it is not the symptom's target
			b.WriteString(i18n.T("rep.diag-target", targetText(*d.Target)))
		}
		if d.By == "ai" {
			b.WriteString(i18n.T("rep.confidence", c.Confidence))
		}
	}

	if x := escalationOf(run); x != nil {
		if x.Skipped == "" {
			b.WriteString(i18n.T("rep.escalated", orDash(x.From), x.Trigger, orDash(x.To)))
		} else {
			b.WriteString(i18n.T("rep.escalate-skipped", x.Trigger, orDash(x.To), x.Skipped))
		}
	}

	if d != nil && len(d.Hypotheses) > 0 {
		b.WriteString(i18n.T("rep.h.evidence"))
		for i, h := range d.Hypotheses {
			mark := i18n.T("rep.hyp.fail")
			if h.Accepted {
				mark = i18n.T("rep.hyp.pass")
			}
			b.WriteString(i18n.T("rep.hyp", i, h.Statement, mark))
			if len(h.Claims) == 0 {
				b.WriteString(i18n.T("rep.hyp.no-claims"))
				continue
			}
			b.WriteString(i18n.T("rep.claims.header"))
			for _, cl := range h.Claims {
				ok := "✗"
				if cl.Holds {
					ok = "✓"
				}
				got := valueText(cl.Evidence)
				if cl.Note != "" && !cl.Holds {
					got += i18n.T("rep.paren", cl.Note)
				}
				fmt.Fprintf(&b, "| `%s` | `%s` | %s | %s |\n", cell(cl.Evidence.Query, 300), cell(cl.Expect, 80), cell(got, 300), ok)
			}
		}
	}

	b.WriteString(i18n.T("rep.h.would"))
	if d != nil && d.Mitigation != nil {
		writeMitigation(&b, d)
	}
	if rc := s.Annotations[contract.AnnotationRecentChange]; rc != "" {
		b.WriteString(i18n.T("rep.recent-change", strings.TrimSpace(rc)))
	}
	if d != nil && d.Mitigation != nil {
		b.WriteString(i18n.T("rep.step2"))
	}
	switch {
	case d == nil || d.Conclusion == nil:
		b.WriteString(i18n.T("rep.would.no-conclusion"))
	case d.Conclusion.Layer == contract.L0NoFix:
		b.WriteString(i18n.T("rep.would.l0"))
	case d.Fix == nil:
		b.WriteString(i18n.T("rep.would.no-fix"))
	case d.Conclusion.Layer == contract.L3Code || d.Conclusion.Layer == contract.L4Factory || d.Fix.Plugin == "issue":
		b.WriteString(i18n.T("rep.would.code", layerText(d.Conclusion.Layer)))
		for _, k := range []string{"title", "body"} {
			if v, ok := d.Fix.Fields[k]; ok {
				b.WriteString(i18n.T("rep.kv", k, v))
			}
		}
	default:
		f := d.Fix
		b.WriteString(i18n.T("rep.would.fix", f.Plugin))
		b.WriteString(i18n.T("rep.op", f.Op))
		if f.File != "" {
			b.WriteString(i18n.T("rep.file", f.File))
		}
		if f.Path != "" {
			b.WriteString(i18n.T("rep.path", f.Path))
		}
		if f.Value != nil {
			b.WriteString(i18n.T("rep.value", f.Value))
		}
		if len(f.Fields) > 0 {
			keys := make([]string, 0, len(f.Fields))
			for k := range f.Fields {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				b.WriteString(i18n.T("rep.kv", k, f.Fields[k]))
			}
		}
		if len(f.NeedsHuman) > 0 {
			b.WriteString(i18n.T("rep.needs-human", strings.Join(f.NeedsHuman, i18n.T("sep.enum"))))
		}
		if d.By == "ai" {
			if d.ReportOnly {
				b.WriteString(i18n.T("rep.gate.closed", orDash(d.Reason)))
			} else {
				b.WriteString(i18n.T("rep.gate.open", orDash(d.Reason)))
			}
		}
	}
	if d != nil && len(d.Excludes) > 0 {
		b.WriteString(i18n.T("rep.excludes", strings.Join(d.Excludes, i18n.T("sep.items"))))
	}
	if d != nil && d.Verify != nil {
		v := d.Verify
		b.WriteString(i18n.T("rep.verify", v.Within, v.Query, v.Expect, orDefault(v.Hold, "1h")))
	}

	b.WriteString(i18n.T("rep.h.why-report"))
	if o := inc.Outcome; o != nil && o.Note != "" && !strings.HasPrefix(o.Note, i18n.T("srv.report-only-mode")) {
		// PR mode: the incident ended report-only on the way (a change the fixer plugin refused, no landable fix …)
		b.WriteString(i18n.T("rep.end-note", o.Note))
	} else {
		b.WriteString(i18n.T("rep.why-report"))
	}
	if d != nil && d.Reason != "" {
		b.WriteString(i18n.T("rep.diag-note", d.Reason))
	}

	if run != nil {
		b.WriteString(i18n.T("rep.h.ai"))
		if run.Escalation != nil {
			writeEscalation(&b, run)
		}
		b.WriteString(i18n.T("rep.ai.stats",
			orDash(d.Model), run.Turns, run.Queries, run.Attempts, run.ProtocolErrors, run.Duration.Round(time.Second), costText(run.CostUSD)))
		if len(run.Votes) > 0 {
			b.WriteString(i18n.T("rep.ai.votes", strings.Join(run.Votes, i18n.T("sep.enum"))))
		}
		if len(run.RecheckFailures) > 0 {
			b.WriteString(i18n.T("rep.ai.recheck-failed"))
			for _, f := range run.RecheckFailures {
				b.WriteString(i18n.T("rep.ai.recheck-item", f.Attempt, f.Hypothesis, cell(f.Expr, 200), f.Expect, cell(f.Got, 200)))
			}
		}
		if len(run.Recorded) > 0 {
			b.WriteString(i18n.T("rep.ai.queries"))
			keys := make([]string, 0, len(run.Recorded))
			for k := range run.Recorded {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				rec := run.Recorded[k]
				fmt.Fprintf(&b, "  - `%s` → %s\n", cell(k, 300), cell(valueText(contract.Evidence{Value: rec.Value, Text: rec.Text}), 200))
			}
		}
		if len(run.Removed) > 0 {
			b.WriteString(i18n.T("rep.ai.removed", len(run.Removed)))
		}
		b.WriteString(i18n.T("rep.ai.full", inc.ID))
	}

	b.WriteString(i18n.T("rep.label"))
	return b.String()
}

func byText(d *contract.Diagnosis) string {
	switch d.By {
	case "rule":
		if d.Rule != "" {
			return i18n.T("rep.by.rule", d.Rule)
		}
		return i18n.T("rep.by.rule-none")
	case "ai":
		return i18n.T("rep.by.ai", orDash(d.Model))
	}
	return orDash(d.By)
}

func layerText(l contract.Layer) string {
	switch l {
	case contract.L0NoFix:
		return i18n.T("rep.layer.L0")
	case contract.L1Config:
		return i18n.T("rep.layer.L1")
	case contract.L2Spec:
		return i18n.T("rep.layer.L2")
	case contract.L3Code:
		return i18n.T("rep.layer.L3")
	}
	return string(l)
}

func targetText(t contract.Target) string {
	var parts []string
	if t.Kind != "" {
		parts = append(parts, t.Kind)
	}
	for _, p := range []string{t.Namespace, t.Name, t.API} {
		if p != "" {
			parts = append(parts, p)
		}
	}
	if len(parts) == 0 {
		return i18n.T("rep.unknown")
	}
	return strings.Join(parts, " / ")
}

func valueText(e contract.Evidence) string {
	var parts []string
	if e.Value != nil {
		parts = append(parts, strconv.FormatFloat(*e.Value, 'g', 6, 64))
	}
	if e.Text != "" {
		parts = append(parts, strings.ReplaceAll(e.Text, "\n", "; "))
	}
	if len(parts) == 0 {
		return i18n.T("rep.empty")
	}
	return strings.Join(parts, " ")
}

// cell: one Markdown table cell / inline code span (no newlines, no pipes, bounded length).
func cell(s string, n int) string {
	s = strings.NewReplacer("\n", " ", "|", "\\|", "`", "'").Replace(s)
	if r := []rune(s); len(r) > n {
		s = string(r[:n]) + "…"
	}
	return s
}

func orDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

// writeMitigation: the mitigation that would be proposed first (design §6.7).
func writeMitigation(b *strings.Builder, d *contract.Diagnosis) {
	m := d.Mitigation
	f := m.Fix
	b.WriteString(i18n.T("rep.mit.step1"))
	b.WriteString(i18n.T("rep.mit.op", f.Plugin, f.Op))
	if len(f.Fields) > 0 {
		keys := make([]string, 0, len(f.Fields))
		for k := range f.Fields {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var parts []string
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s=%v", k, f.Fields[k]))
		}
		b.WriteString(i18n.T("rep.paren", strings.Join(parts, i18n.T("sep.list2"))))
	}
	b.WriteString("\n")
	if m.Why != "" {
		b.WriteString(i18n.T("rep.mit.why", m.Why))
	}
	switch {
	case d.Conclusion == nil || d.Conclusion.Layer == contract.L0NoFix:
		b.WriteString(i18n.T("rep.mit.never"))
	case m.ReportOnly && refusedByPlugin(m.Reason):
		b.WriteString(i18n.T("rep.mit.refused", m.Reason))
	case m.ReportOnly:
		b.WriteString(i18n.T("rep.mit.gate.closed", orDash(m.Reason)))
	default:
		if m.Reason != "" {
			b.WriteString(i18n.T("rep.mit.gate.open", m.Reason))
		}
		b.WriteString(i18n.T("rep.mit.pr"))
	}
	if v := m.Verify; v != nil {
		b.WriteString(i18n.T("rep.mit.verify", orDefault(v.Within, "2h"), v.Query, v.Expect, orDefault(v.Hold, "15m")))
	} else {
		b.WriteString(i18n.T("rep.mit.verify-default"))
	}
	b.WriteString("\n")
}

// writeEscalation: both runs when the primary model's outcome matched ai.escalate.when (design §4.2).
func writeEscalation(b *strings.Builder, run *ai.Run) {
	x := run.Escalation
	b.WriteString(i18n.T("rep.esc.h"))
	primary := run
	if x.Primary != nil {
		primary = x.Primary
	}
	b.WriteString(i18n.T("rep.esc.primary", orDash(x.From), runConclusion(primary),
		primary.Turns, primary.Queries, len(primary.RecheckFailures), costText(primary.CostUSD)))
	b.WriteString(i18n.T("rep.esc.why", x.Trigger, x.Reason))
	if x.Skipped != "" {
		b.WriteString(i18n.T("rep.esc.skipped", orDash(x.To), x.Skipped, costText(x.CostUSD)))
		return
	}
	b.WriteString(i18n.T("rep.esc.used",
		orDash(x.To), runConclusion(run), costText(x.CostUSD), orDash(x.To)))
	b.WriteString(i18n.T("rep.esc.total", costText(primary.CostUSD+x.CostUSD)))
	b.WriteString(i18n.T("rep.esc.investigation"))
}

func escalationOf(r *ai.Run) *ai.Escalation {
	if r == nil {
		return nil
	}
	return r.Escalation
}

// runConclusion: one run's verdict in a few words.
func runConclusion(r *ai.Run) string {
	d := r.Diagnosis
	if c := d.Conclusion; c != nil {
		return i18n.T("rep.run.conclusion", c.Category, c.Layer, c.Confidence, cell(c.Cause, 200))
	}
	return i18n.T("rep.run.none") + cell(orDash(d.Reason), 200)
}

func costText(usd float64) string {
	if usd == 0 {
		return i18n.T("rep.cost.zero")
	}
	return fmt.Sprintf("$%.4f", usd)
}
