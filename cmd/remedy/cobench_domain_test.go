package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/context/nodecomponents"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
	"github.com/MIERAI/remedy-platform/internal/diffdx"
	"github.com/MIERAI/remedy-platform/internal/domain"
)

const lookalike = "../../eval/discriminate/k8s-lookalike.yaml"

func TestCobenchExperts(t *testing.T) {
	chk, err := ai.LoadDiscrimination(lookalike)
	if err != nil {
		t.Fatal(err)
	}
	src := replayCase(t, healthyBase())
	var r cobenchCase
	all := (&cobenchDomain{checklist: chk}).experts(src, "ns", &r)
	var names []string
	for _, e := range all.Experts {
		names = append(names, e.Name)
	}
	if strings.Join(names, ",") != strings.Join(cobenchExpertNames, ",") || all.Triage != nil {
		t.Fatalf("experts %v (every look-alike group of the checklist must be an expert)", names)
	}
	routed := (&cobenchDomain{routed: true, checklist: chk}).experts(src, "ns", &r)
	if routed.Triage == nil || len(routed.Triage(context.Background(), contract.Symptom{}).Domains) != 0 {
		t.Fatal("routed triage of a healthy case")
	}
	// the node expert's evidence is the node_components document, recorded on the case
	node := all.Experts[0]
	if node.Vocab != decide.VocabV03 || node.Prompt != ai.NodeExpertPrompt() {
		t.Fatalf("node expert: vocab %q", node.Vocab)
	}
	if doc := node.Docs(context.Background(), contract.Symptom{})[nodecomponents.DocName]; doc == "" || doc != r.NodeDoc ||
		!strings.HasPrefix(doc, nodecomponents.Lead) {
		t.Fatalf("node document %q (recorded %q)", doc, r.NodeDoc)
	}
	// the code expert's capability is the replay's code reading
	for _, e := range all.Experts {
		if e.Name == "code" {
			e.Enable()
		}
	}
	if !src.CodePath {
		t.Fatal("code expert did not turn code reading on")
	}
}

// TestNodeComponentsAnnotation: the document's annotation is the key the triage and the differential read.
func TestNodeComponentsAnnotation(t *testing.T) {
	for _, k := range []string{domain.NodeComponentsAnnotation, diffdx.NodeComponentsAnnotation} {
		if k != nodecomponents.Annotation {
			t.Fatalf("node_components annotation keys differ: %q vs %q", k, nodecomponents.Annotation)
		}
	}
	if ai.DocMarkers[nodecomponents.DocName][0] != nodecomponents.Lead {
		t.Fatal("DocMarkers does not know the node_components document")
	}
}

// writeFormat: an answer format file with the two fields the scorer reads.
func writeFormat(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "format.json")
	af := `{"fields":[{"name":"benchmark_object","desc":"the object"},{"name":"benchmark_root_cause","desc":"the cause"}],"task":"ns %s: %s"}`
	if err := os.WriteFile(p, []byte(af), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func cobenchArgs(format string, extra ...string) []string {
	return append([]string{"--bench", "B", "--cases", "C", "--answer-format", format, "--model", "m", "--model-cmd", "cmd", "--out", "O"}, extra...)
}

// TestCobenchConfigB: the "B" arm (--extra-reminder --domain --domain-checklist) builds the diagnoser with the switches
// the research branch's runner set: the extra conclusion fields with their reminder, vocabulary v0.2, the routed
// domain experts (node, the three look-alike groups, code) and the checklists in gate mode; code reading starts off
// (the code expert turns it on).
func TestCobenchConfigB(t *testing.T) {
	f, err := parseCobench(cobenchArgs(writeFormat(t), "--extra-reminder", "--domain", "--domain-checklist", lookalike))
	if err != nil {
		t.Fatal(err)
	}
	o := f.opts
	if !o.reminder || o.domain == nil || !o.domain.routed || o.nodeExpert || o.codePath || o.disc != nil || len(o.fields) != 2 ||
		o.maxTurns != 12 || o.maxQueries != 24 || f.parallel != 4 {
		t.Fatalf("parsed %+v", o)
	}
	src := replayCase(t, healthyBase())
	var r cobenchCase
	d := cobenchDiagnoser(scriptedNone{}, src, "ns", "task", o, &r)
	if !d.ExtraReminder || len(d.ExtraFields) != 2 || d.ExtraFields[0].Name != "benchmark_object" || d.ExtraFields[1].Name != "benchmark_root_cause" {
		t.Fatalf("extra fields %+v reminder %v", d.ExtraFields, d.ExtraReminder)
	}
	if d.Vocab != decide.VocabV02 || d.MaxTurns != 12 || d.MaxQueries != 24 || d.MaxExprLen != 600 || d.DiscriminateMode != ai.DiscriminateGate || d.Discriminate != nil {
		t.Fatalf("diagnoser vocab %q turns %d queries %d expr %d mode %q", d.Vocab, d.MaxTurns, d.MaxQueries, d.MaxExprLen, d.DiscriminateMode)
	}
	if d.Domain == nil || d.Domain.Triage == nil || len(d.Domain.Experts) != len(cobenchExpertNames) || src.CodePath {
		t.Fatalf("domain %+v code path %v", d.Domain, src.CodePath)
	}
	if docs := d.Docs(contract.Symptom{}); docs["task"] != "task" || len(docs) != 1 {
		t.Fatalf("docs %v", docs)
	}

	// the other arms and the switch checks
	if f, err = parseCobench(cobenchArgs(writeFormat(t), "--all-experts", "--domain-checklist", lookalike)); err != nil || f.opts.domain.routed {
		t.Fatalf("--all-experts: %v", err)
	}
	if d := cobenchDiagnoser(scriptedNone{}, src, "ns", "t", f.opts, &r); d.Domain.Triage != nil {
		t.Fatal("--all-experts must not route")
	}
	f, err = parseCobench(cobenchArgs(writeFormat(t), "--node-expert"))
	if err != nil {
		t.Fatal(err)
	}
	if d := cobenchDiagnoser(scriptedNone{}, src, "ns", "t", f.opts, &r); d.Domain == nil || d.Domain.Triage != nil || len(d.Domain.Experts) != 1 || d.Domain.Experts[0].Name != "node" {
		t.Fatalf("--node-expert: %+v", d.Domain)
	}
	for _, bad := range [][]string{
		{"--domain", "--all-experts", "--domain-checklist", lookalike},
		{"--domain"},
		{"--domain", "--domain-checklist", lookalike, "--code-path"},
		{"--discriminate", lookalike, "--discriminate-mode", "loud"},
	} {
		if _, err := parseCobench(cobenchArgs(writeFormat(t), bad...)); err == nil {
			t.Fatalf("%v: accepted", bad)
		}
	}
}

// scriptedNone: a model that is never called (the diagnoser is only built).
type scriptedNone struct{}

func (scriptedNone) ID() string { return "none" }
func (scriptedNone) Complete(context.Context, string) (string, error) {
	return "", context.Canceled
}

// TestCobenchSummary: the scores read the extra fields the scorer reads (strict = accepted only).
func TestCobenchSummary(t *testing.T) {
	truth := map[string]string{"fault_object": "app/web", "root_cause": "OOM"}
	rs := []cobenchCase{
		{Truth: truth, Accepted: true, Extra: map[string]string{"benchmark_object": "app/web", "benchmark_root_cause": "oom"}, TokensIn: 5,
			Conclusion: &contract.Conclusion{CulpritObject: "Pod/ns/web-5d8f-abc12"}},
		{Truth: truth, Accepted: false, Extra: map[string]string{"benchmark_object": "app/web", "benchmark_root_cause": "OOM"}, TokensIn: 7},
		{Truth: truth, Error: "boom"},
	}
	s := cobenchSummary(rs)
	if s["cases_with_result"] != 2 || s["accepted_conclusions"] != 1 || s["tokens_in"] != 12 || s["culprit_object_CA_accepted"] != 1 {
		t.Fatalf("summary %v", s)
	}
	if st := s["strict_platform_accepted"].(map[string]int); st["JRA"] != 1 {
		t.Fatalf("strict %v", st)
	}
	if le := s["lenient_last_stated"].(map[string]int); le["JRA"] != 2 {
		t.Fatalf("lenient %v", le)
	}
}
