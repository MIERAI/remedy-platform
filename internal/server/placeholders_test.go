package server

import (
	"context"
	"encoding/json"
	"os"
	"regexp"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/diagnose"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/propose"
	"github.com/MIERAI/remedy-platform/internal/rule"
)

// placeholderRe: a template variable that was not expanded ($label_x, $name, $namespace, $api, $annotation_x, ${…}).
var placeholderRe = regexp.MustCompile(`\$(label_|annotation_|name\b|namespace\b|api\b|\{)`)

// Every shipped rule, on every case it matches: the diagnosis, the report and the PR title / body (fix and
// mitigation) carry no unexpanded template variable.
func TestNoUnexpandedPlaceholders(t *testing.T) {
	set, err := rule.LoadDir("../../rules")
	if err != nil {
		t.Fatal(err)
	}
	cases, err := diagnose.LoadCases("../../testdata/cases")
	if err != nil {
		t.Fatal(err)
	}
	rep := &MarkdownReporter{Dir: t.TempDir()}
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	checked := 0
	for _, c := range cases {
		r := diagnose.RunCase(context.Background(), set, c)
		d := r.Diagnosis
		if d.Conclusion == nil || d.Rule == "" {
			continue
		}
		checked++
		check := func(what, s string) {
			if m := placeholderRe.FindString(s); m != "" {
				t.Errorf("%s (rule %s): %s has an unexpanded %q:\n%s", c.ID, d.Rule, what, m, s)
			}
		}
		b, _ := json.Marshal(d)
		check("diagnosis", string(b))
		inc := port.Incident{ID: "inc-" + c.ID, Symptom: c.Symptom, Diagnosis: &d, CreatedAt: now, State: StateReportOnly}
		p, err := rep.Report(context.Background(), inc)
		if err != nil {
			t.Fatal(err)
		}
		md, _ := os.ReadFile(p)
		check("report", string(md))
		if d.Fix != nil {
			if prop, err := propose.Build(inc.ID, c.Symptom, d, nil, now); err == nil {
				check("PR title", propose.Title(prop))
				check("PR body", propose.Body(prop, propose.BodyInput{Symptom: c.Symptom}))
			}
		}
		if d.Mitigation != nil {
			if prop, err := propose.BuildMitigation(inc.ID, c.Symptom, d, nil, now); err == nil {
				check("mitigation PR body", propose.MitigationBody(prop, propose.BodyInput{Symptom: c.Symptom}))
			}
		}
	}
	if checked < 10 {
		t.Fatalf("only %d cases with a rule diagnosis", checked)
	}
}
