package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/diagnose"
	"github.com/MIERAI/remedy-platform/internal/port"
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
			shadows = append(shadows, e.Shadow.Stage+": "+e.Shadow.Entry+" "+e.Shadow.Fix)
		case e.Propose != nil && e.Propose.PR != "":
			prs++
		}
	}
	return rule, shadows, prs
}

// Off, and on without overrides (every entry active): drift-resync concludes and a PR is opened, nothing is shadowed.
// drift-resync shadow: the next active match (service-misrouted, report-only) concludes as if drift-resync were not
// loaded, and drift-resync's would-be conclusion is recorded; no PR. Demoted: the same conclusion, nothing recorded.
func TestKnowledgeShadow(t *testing.T) {
	for name, tc := range map[string]struct {
		knowledge, ovr string
		rule, shadow   string
		prs            int
	}{
		"off":           {rule: "drift-resync", prs: 1},
		"off+overrides": {knowledge: "knowledge_runtime: {overrides: ovr.yaml}\n", ovr: ovrFile("shadow"), rule: "drift-resync", prs: 1},
		"on, active":    {knowledge: "knowledge_runtime: {shadow: true}\n", rule: "drift-resync", prs: 1},
		"shadow":        {knowledge: "knowledge_runtime: {shadow: true, overrides: ovr.yaml}\n", ovr: ovrFile("shadow"), rule: "service-misrouted", shadow: "rules: drift-resync@1 gitops/resync"},
		"demoted":       {knowledge: "knowledge_runtime: {shadow: true, overrides: ovr.yaml}\n", ovr: ovrFile("demoted"), rule: "service-misrouted"},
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
		if _, err := loadCfg(t, dir, "mode: pr\nrules: ["+rules+"]\nknowledge_runtime: {shadow: true, overrides: ovr.yaml}\n"); err == nil || !strings.Contains(err.Error(), "knowledge_runtime.overrides") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// With tracing off the shadow conclusion is still on the diagnosis and on the outcome built from it.
func TestKnowledgeShadowWithoutTrace(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ovr.yaml"), []byte(ovrFile("shadow")), 0o644); err != nil {
		t.Fatal(err)
	}
	c := corpusConfig(t, dir, "mode: pr\nrules: [rules]\nknowledge_runtime: {shadow: true, overrides: ovr.yaml}\n")
	cs, err := diagnose.LoadCase("../../testdata/cases/k8s-drift-service-edited.json")
	if err != nil {
		t.Fatal(err)
	}
	eng, err := ruleEngine(c, casesrc.NewSources(cs))
	if err != nil {
		t.Fatal(err)
	}
	d, err := c.traceDiagnoser(nil, eng, nil).Diagnose(t.Context(), cs.Symptom)
	if err != nil || d.Rule != "service-misrouted" || len(d.Shadow) != 1 || d.Shadow[0].Entry != "drift-resync@1" || d.Shadow[0].Fix != "gitops/resync" {
		t.Fatalf("diagnosis %s %+v %v", d.Rule, d.Shadow, err)
	}
	o := outcome(port.Incident{ID: "i", Diagnosis: &d}, contract.OutcomeResolved, time.Now(), "")
	if len(o.Shadow) != 1 || o.Shadow[0] != d.Shadow[0] {
		t.Fatalf("outcome %+v", o.Shadow)
	}
}

// The differential trees split by status: a shadow tree is evaluated on its own, a demoted one is in neither set; off:
// every tree active.
func TestTreesByStatus(t *testing.T) {
	dir := t.TempDir()
	ovr := "schema: knowledge-overrides/v1\noverrides:\n  - {id: 'diffdx:image', status: shadow, reason: r, date: 2026-12-15}\n" +
		"  - {id: 'diffdx:node', status: demoted, reason: r, date: 2026-12-15}\n"
	if err := os.WriteFile(filepath.Join(dir, "ovr.yaml"), []byte(ovr), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, on := range []bool{false, true} {
		body := "mode: pr\nrules: [rules]\ndifferential: {enabled: true}\nknowledge_runtime: {overrides: ovr.yaml}\n"
		if on {
			body = strings.Replace(body, "{overrides", "{shadow: true, overrides", 1)
		}
		c := corpusConfig(t, dir, body)
		all, err := c.differentialTrees()
		if err != nil {
			t.Fatal(err)
		}
		active, shadow, _ := c.treesByStatus(all)
		if !on {
			if active != all || shadow != nil {
				t.Fatal("off: trees split")
			}
			continue
		}
		if shadow == nil || len(shadow.Trees) != 1 || shadow.Trees[0].Name != "image" || len(active.Trees) != len(all.Trees)-2 {
			t.Fatalf("split: active %d of %d, shadow %+v", len(active.Trees), len(all.Trees), shadow)
		}
		for _, tr := range active.Trees {
			if tr.Name == "image" || tr.Name == "node" {
				t.Fatalf("%s still active", tr.Name)
			}
		}
	}
}
