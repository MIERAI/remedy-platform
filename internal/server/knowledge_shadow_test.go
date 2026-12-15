package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/diagnose"
	"github.com/MIERAI/remedy-platform/internal/source/casesrc"
	"github.com/MIERAI/remedy-platform/internal/trace"
)

// shadowRun: the drift-resync case through a fresh server under knowledge (a remedy.yaml knowledge section, "" =
// none) with the override file ovr ("" = none): its trace events.
func shadowRun(t *testing.T, knowledge, ovr string) []trace.Event {
	t.Helper()
	dir := t.TempDir()
	if ovr != "" {
		if err := os.WriteFile(filepath.Join(dir, "ovr.yaml"), []byte(ovr), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	c := corpusConfig(t, dir, "mode: pr\nrules: [rules]\n"+knowledge)
	cs, err := diagnose.LoadCase("../../testdata/cases/k8s-drift-service-edited.json")
	if err != nil {
		t.Fatal(err)
	}
	var evs []trace.Event
	tr := &trace.Tracer{Sink: func(e trace.Event) { evs = append(evs, e) }}
	corpusRun(t, c, tr, false, casesrc.NewSources(cs), nil, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), cs.Symptom)
	return evs
}

func ovrFile(status string) string {
	return "schema: knowledge-overrides/v1\noverrides:\n  - {id: drift-resync, status: " + status + ", reason: test, date: 2026-12-15}\n"
}

// summary: the decision's rule, the shadow events' entry and fix op, the number of proposals with a PR.
func summary(evs []trace.Event) (rule string, shadows []string, prs int) {
	for _, e := range evs {
		switch {
		case e.Decision != nil && e.Decision.Verdict != nil:
			rule = e.Decision.Verdict.Rule
		case e.Shadow != nil:
			s := e.Shadow.Entry
			if v := e.Shadow.Verdict; v != nil && v.Fix != nil && v.Conclusion != nil {
				s += " " + v.Fix.Op
			}
			shadows = append(shadows, e.Shadow.Stage+": "+s)
		case e.Propose != nil && e.Propose.PR != "":
			prs++
		}
	}
	return rule, shadows, prs
}

// Off, and on without overrides (every entry active): the rule concludes and a PR is opened, nothing is shadowed.
// Shadow: the rule stage abstains, the conclusion it would have given is a shadow event, no conclusion, no PR.
// Demoted: no conclusion, no PR, no shadow event.
func TestKnowledgeShadow(t *testing.T) {
	for name, tc := range map[string]struct {
		knowledge, ovr string
		rule, shadow   string
		prs            int
	}{
		"off":           {rule: "drift-resync", prs: 1},
		"off+overrides": {knowledge: "knowledge: {overrides: ovr.yaml}\n", ovr: ovrFile("shadow"), rule: "drift-resync", prs: 1},
		"on, active":    {knowledge: "knowledge: {shadow: true}\n", rule: "drift-resync", prs: 1},
		"shadow":        {knowledge: "knowledge: {shadow: true, overrides: ovr.yaml}\n", ovr: ovrFile("shadow"), shadow: "rules: drift-resync@1 resync"},
		"demoted":       {knowledge: "knowledge: {shadow: true, overrides: ovr.yaml}\n", ovr: ovrFile("demoted")},
	} {
		rule, shadows, prs := summary(shadowRun(t, tc.knowledge, tc.ovr))
		if rule != tc.rule || strings.Join(shadows, "|") != tc.shadow || prs != tc.prs {
			t.Errorf("%s: rule %q shadows %q PRs %d; want %q %q %d", name, rule, shadows, prs, tc.rule, tc.shadow, tc.prs)
		}
	}
}

// An override naming an unknown entry, a bad status or a line without a reason refuses the configuration.
func TestKnowledgeOverridesRefused(t *testing.T) {
	for name, ovr := range map[string]string{
		"unknown id": "schema: knowledge-overrides/v1\noverrides:\n  - {id: no-such-rule, status: shadow, reason: r, date: 2026-12-15}\n",
		"bad status": "schema: knowledge-overrides/v1\noverrides:\n  - {id: drift-resync, status: retired, reason: r, date: 2026-12-15}\n",
		"no reason":  "schema: knowledge-overrides/v1\noverrides:\n  - {id: drift-resync, status: shadow, date: 2026-12-15}\n",
	} {
		dir := t.TempDir()
		rules, _ := filepath.Abs("../../rules")
		if err := os.WriteFile(filepath.Join(dir, "ovr.yaml"), []byte(ovr), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := loadCfg(t, dir, "mode: pr\nrules: ["+rules+"]\nknowledge: {shadow: true, overrides: ovr.yaml}\n"); err == nil || !strings.Contains(err.Error(), "knowledge.overrides") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
