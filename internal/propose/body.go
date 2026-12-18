package propose

import (
	"fmt"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
)

// Footer: the last line of every PR body (in the configured language).
func Footer() string { return i18n.T("pr.footer") }

// BodyInput: what the PR body needs besides the proposal.
type BodyInput struct {
	Symptom    contract.Symptom
	FixSummary string     // the fixer plugin's one-line summary (business language)
	Rejection  *Rejection // an earlier rejection of the same proposal id (proposed again: evidence changed)
	// ColdStart: a low-trust draft PR of the accuracy gate's cold start (coldstart.go): the body opens with the
	// warning paragraph.
	ColdStart bool
}

// symptomKind / layerName / layerWhy / knownExclude: catalog lookups ("" when the catalog has none).
func symptomKind(kind string) string       { return lookup("symptom." + kind) }
func layerName(l contract.Layer) string    { return lookup("pr.layer." + string(l)) }
func layerWhyText(l contract.Layer) string { return lookup("pr.layerwhy." + string(l)) }

// knownExclude: business-language explanations of commonly excluded fixes.
func knownExclude(x string) (string, bool) {
	s := lookup("exclude." + x)
	return s, s != ""
}

func lookup(key string) string {
	s, _ := i18n.Lookup(key)
	return s
}

// Title: one line, Chinese. A gitops fix names the namespace too: the same workload exists in every
// environment and the fix changes only one.
func Title(p contract.Proposal) string {
	name := TargetName(p.Target)
	if p.Change.Plugin == "gitops" && p.Target.Namespace != "" && p.Target.API == "" {
		name = p.Target.Namespace + "/" + name
	}
	if p.Track == contract.TrackMitigation {
		return i18n.T("pr.title.mitigation", name, ChangeText(p.Change))
	}
	return fmt.Sprintf("[remedy] %s: %s", name, ChangeText(p.Change))
}

// gitopsResourceKeys / gitopsProbeKeys: the Fields of the gitops ops, in display order.
var (
	gitopsResourceKeys = []string{"limits.cpu", "limits.memory", "requests.cpu", "requests.memory"}
	gitopsProbeKeys    = []struct{ key, name string }{{"path", "path"}, {"port", "port"},
		{"initial_delay_seconds", "initialDelaySeconds"}, {"period_seconds", "periodSeconds"},
		{"timeout_seconds", "timeoutSeconds"}, {"failure_threshold", "failureThreshold"}}
)

// ChangeText: what the change does, in business language.
func ChangeText(c contract.FixSpec) string {
	f := func(k string) string {
		if v, ok := c.Fields[k]; ok && v != nil {
			return strings.TrimSpace(fmt.Sprint(v))
		}
		return ""
	}
	switch c.Op {
	case "set":
		return i18n.T("change.set", c.Path, c.Value)
	case "set-load":
		var parts []string
		if q := f("qps"); q != "" {
			parts = append(parts, "QPS "+q)
		}
		if p := f("p99_seconds"); p != "" {
			parts = append(parts, "p99 "+p+"s")
		}
		return i18n.T("change.set-load", strings.Join(parts, i18n.T("sep.list")))
	case "append-example":
		return i18n.T("change.append-example")
	case "add-rule":
		return i18n.T("change.add-rule", f("constraint"))
	case "set-resources":
		var parts []string
		for _, k := range gitopsResourceKeys {
			if v := f(k); v != "" {
				parts = append(parts, k+" "+v)
			}
		}
		if c := f("container"); c != "" {
			return i18n.T("change.set-resources.container", c, strings.Join(parts, i18n.T("sep.list")))
		}
		return i18n.T("change.set-resources", strings.Join(parts, i18n.T("sep.list")))
	case "set-probe":
		var parts []string
		for _, k := range gitopsProbeKeys {
			if v := f(k.key); v != "" {
				parts = append(parts, k.name+" "+v)
			}
		}
		probe := lookup("probe." + f("probe"))
		if probe == "" {
			probe = f("probe")
		}
		return i18n.T("change.set-probe", probe, strings.Join(parts, i18n.T("sep.list")))
	case "set-replicas":
		return i18n.T("change.set-replicas", c.Value)
	case "rollback":
		who := ""
		if c := f("container"); c != "" {
			who = i18n.T("change.rollback.container", c)
		}
		if from, to := f("from"), f("to"); from != "" && to != "" {
			return i18n.T("change.rollback", who, from, to)
		}
		return i18n.T("change.rollback.previous", who)
	case "scale-out":
		return i18n.T("change.scale-out", f("by"))
	case "restore-probe":
		return i18n.T("change.restore-probe", f("probe"))
	case "revert":
		return i18n.T("change.revert", f("revert"))
	case "revert-change":
		return i18n.T("change.revert-change")
	case "resync":
		return i18n.T("change.resync", f("kind"), f("name"))
	case "add-domain-value":
		v := f("value")
		if v == "" {
			v = i18n.T("change.add-domain-value.new")
		}
		return i18n.T("change.add-domain-value", v, f("table"), f("column"))
	default:
		s := c.Op
		if c.Path != "" {
			s += " " + c.Path
		}
		return s
	}
}

func fmtTime(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	return t.UTC().Format("2006-01-02 15:04 UTC")
}

func fmtValue(e contract.Evidence) string {
	if e.Value != nil {
		s := fmt.Sprintf("%.4f", *e.Value)
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
		if s == "-0" {
			s = "0"
		}
		return s
	}
	if e.Text != "" {
		return e.Text
	}
	return "—"
}

// cell: safe inside a Markdown table cell.
func cell(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	s = strings.ReplaceAll(s, "|", `\|`)
	if s == "" {
		return "—"
	}
	return s
}

func code(s string) string {
	if s == "" {
		return "—"
	}
	s = strings.Join(strings.Fields(s), " ")
	s = strings.ReplaceAll(s, "|", `\|`)
	if strings.Contains(s, "`") {
		return "`` " + s + " ``"
	}
	return "`" + s + "`"
}

// EvidenceTable: the evidence as a Markdown table.
func EvidenceTable(ev []contract.Evidence) string {
	if len(ev) == 0 {
		return i18n.T("pr.evidence.none") + "\n"
	}
	var b strings.Builder
	b.WriteString(i18n.T("pr.evidence.header") + "\n|---|---|---|---|---|---|\n")
	for _, e := range ev {
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s |\n", cell(e.Name), cell(fmtValue(e)), cell(e.Window), cell(e.Source), code(e.Query), fmtTime(e.At))
	}
	return b.String()
}

// DiagnosedBy: who diagnosed, in one line.
func DiagnosedBy(d contract.DiagnosisRef) string {
	switch d.By {
	case "rule":
		return i18n.T("pr.by.rule", d.Rule)
	case "ai":
		s := i18n.T("pr.by.ai", d.Model)
		if d.Confidence > 0 {
			s += i18n.T("pr.by.ai.confidence", d.Confidence)
		}
		return s + i18n.T("pr.by.ai.recheck")
	case "human":
		return i18n.T("pr.by.human")
	default:
		if d.By == "" {
			return i18n.T("pr.by.unknown")
		}
		return d.By
	}
}

// writeWhat: the "发生了什么" section.
func writeWhat(b *strings.Builder, p contract.Proposal, in BodyInput) {
	w := func(format string, a ...any) { fmt.Fprintf(b, format, a...) }
	w("## %s\n\n", i18n.T("pr.h.what"))
	s := in.Symptom
	kind := symptomKind(s.Kind)
	if kind == "" {
		kind = s.Kind
	}
	w("- %s%s", i18n.T("pr.what.symptom"), kind)
	if s.Summary != "" {
		w(" — %s", strings.TrimSpace(s.Summary))
	}
	w("\n- %s%s", i18n.T("pr.what.target"), code(TargetName(p.Target)))
	if p.Target.Namespace != "" {
		w("%s", i18n.T("pr.what.ns", code(p.Target.Namespace)))
	}
	w("\n- %s%s\n", i18n.T("pr.what.start"), fmtTime(s.StartsAt))
	w("- %s\n\n", i18n.T("pr.what.incident", code(p.Incident), code(p.ID)))
}

// Body: the PR description (Chinese, four fixed sections + checklist + footer). A mitigation has its
// own body (MitigationBody).
func Body(p contract.Proposal, in BodyInput) string {
	if p.Track == contract.TrackMitigation {
		return MitigationBody(p, in)
	}
	var b strings.Builder
	w := func(format string, a ...any) { fmt.Fprintf(&b, format, a...) }

	if in.ColdStart {
		w("%s\n\n", i18n.T("pr.coldstart.lead"))
	}
	writeWhat(&b, p, in)

	w("## %s\n\n", i18n.T("pr.h.why"))
	w("%s%s\n\n", i18n.T("pr.cause"), strings.TrimSpace(p.Cause))
	b.WriteString(EvidenceTable(p.Evidence))
	w("\n%s\n\n", i18n.T("pr.diagnosed", DiagnosedBy(p.Diagnosis)))

	w("## %s\n\n", i18n.T("pr.h.layer"))
	ln := layerName(p.Layer)
	if ln == "" {
		ln = string(p.Layer)
	}
	w("%s\n\n", i18n.T("pr.layer", ln, layerWhyText(p.Layer)))
	w("%s%s", i18n.T("pr.change"), ChangeText(p.Change))
	if p.Change.File != "" {
		w("(%s)", code(p.Change.File))
	}
	w("\n")
	if in.FixSummary != "" {
		w("\n> %s\n", strings.TrimSpace(in.FixSummary))
	}
	w("\n%s\n\n", i18n.T("pr.excluded"))
	if len(p.ExcludedFixes) == 0 {
		w("- %s\n", i18n.T("pr.excluded.none"))
	}
	for _, x := range p.ExcludedFixes {
		if why, ok := knownExclude(x); ok {
			w("- %s — %s\n", code(x), why)
		} else {
			w("- %s\n", code(x))
		}
	}
	w("\n")

	w("## %s\n\n", i18n.T("pr.h.verify"))
	if v := p.Verify; v != nil {
		hold := v.Hold
		if hold == "" {
			hold = "1h"
		}
		w("- %s\n", i18n.T("pr.verify.query", cell(v.Source), code(v.Query)))
		w("- %s\n", i18n.T("pr.verify.expect", code(v.Expect), hold))
		if c := v.Cause; c != nil {
			w("- %s\n", i18n.T("pr.verify.cause", cell(c.Source), code(c.Query), code(c.Expect)))
		}
		if v.Mitigation {
			w("- %s\n", i18n.T("pr.verify.mitigation"))
		}
		w("- %s\n\n", i18n.T("pr.verify.within", v.Within))
	} else {
		w("%s\n\n", i18n.T("pr.verify.none"))
	}

	if len(p.NeedsHuman) > 0 {
		w("## %s\n\n", i18n.T("pr.h.needs-human"))
		w("%s\n\n", i18n.T("pr.needs-human"))
		for _, f := range p.NeedsHuman {
			w("- [ ] %s\n", code(f))
		}
		w("\n")
	}
	if len(p.PreviousFixes) > 0 {
		w("## %s\n\n%s\n\n", i18n.T("pr.h.previous"), i18n.T("pr.previous"))
		for _, f := range p.PreviousFixes {
			w("- %s\n", code(f))
		}
		w("\n")
	}
	if r := in.Rejection; r != nil && r.Found {
		w("## %s\n\n%s\n\n", i18n.T("pr.h.rejected"), i18n.T("pr.rejected", fmtTime(r.At), strings.TrimSpace(r.Reason)))
	}
	w("---\n%s\n", Footer())
	return b.String()
}

// CommentBody: the evidence update posted on an already open PR (dedupe).
func CommentBody(p contract.Proposal, now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n\n", i18n.T("pr.comment", fmtTime(now), code(p.Incident)))
	b.WriteString(EvidenceTable(p.Evidence))
	fmt.Fprintf(&b, "\n---\n%s\n", Footer())
	return b.String()
}

// MitigationBody: the PR description of a mitigation (design §6.7): why mitigate now, that it is not
// the fix, how the platform confirms it restored service, and what happens to the root cause.
func MitigationBody(p contract.Proposal, in BodyInput) string {
	var b strings.Builder
	w := func(format string, a ...any) { fmt.Fprintf(&b, format, a...) }
	writeWhat(&b, p, in)

	w("## %s\n\n", i18n.T("mit.h.why"))
	w("%s\n\n", i18n.T("mit.not-fix"))
	if p.Why != "" {
		w("- %s%s\n", i18n.T("mit.why"), strings.TrimSpace(p.Why))
	}
	w("- %s", i18n.T("mit.cause", strings.TrimSpace(p.Cause), code(p.Category)))
	if ln := layerName(p.Layer); ln != "" {
		w("%s", i18n.T("mit.cause.layer", ln))
	}
	w("%s\n- %s%s\n\n", i18n.T("mit.cause.end"), i18n.T("mit.diagnosed"), DiagnosedBy(p.Diagnosis))
	b.WriteString(EvidenceTable(p.Evidence))
	w("\n")

	w("## %s\n\n%s\n", i18n.T("mit.h.change"), ChangeText(p.Change))
	if in.FixSummary != "" {
		w("\n> %s\n", strings.TrimSpace(in.FixSummary))
	}
	w("\n%s\n\n", i18n.T("mit.scope"))

	w("## %s\n\n", i18n.T("mit.h.verify"))
	if v := p.Verify; v != nil {
		hold := v.Hold
		if hold == "" {
			hold = "1h"
		}
		w("- %s\n", i18n.T("pr.verify.query", cell(v.Source), code(v.Query)))
		w("- %s\n", i18n.T("mit.verify.expect", code(v.Expect), hold, v.Within))
		w("- %s\n", i18n.T("mit.verify.ok"))
		w("- %s\n\n", i18n.T("mit.verify.fail"))
	}
	if r := in.Rejection; r != nil && r.Found {
		w("## %s\n\n%s\n\n", i18n.T("pr.h.rejected"), i18n.T("mit.rejected", fmtTime(r.At), strings.TrimSpace(r.Reason)))
	}
	w("%s\n\n", i18n.T("mit.close"))
	w("---\n%s\n", Footer())
	return b.String()
}
