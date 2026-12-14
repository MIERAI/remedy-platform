package ai

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
)

var domNonceRe = regexp.MustCompile(`(DATA) [0-9a-f]{16} `)

// stripNonce: the prompt without its per-run data nonce.
func stripNonce(p string) string { return domNonceRe.ReplaceAllString(p, "$1 N ") }

func runPrompt(t *testing.T, set func(d *Diagnoser)) (string, *Run, *Diagnoser) {
	t.Helper()
	m := scripted(concludeLeak)
	d, s := newDiag(t, "INC-1999.json", m)
	set(d)
	r, err := d.Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	return m.prompts[0], r, d
}

func triageTo(domains ...string) func(context.Context, contract.Symptom) Triaged {
	return func(context.Context, contract.Symptom) Triaged {
		return Triaged{Domains: domains, Reasons: []string{"test"}}
	}
}

// TestDomainUnknownIsGeneric: a triage that names no domain applies no expert: the prompt is the generic one.
func TestDomainUnknownIsGeneric(t *testing.T) {
	plain, _, _ := runPrompt(t, func(*Diagnoser) {})
	enabled := false
	got, r, _ := runPrompt(t, func(d *Diagnoser) {
		d.Domain = &DomainExperts{Triage: triageTo(), Experts: []Expert{{Name: "a", Domains: []string{"x"}, Prompt: "\nSECTION-A\n",
			Enable: func() { enabled = true }}}}
	})
	if stripNonce(plain) != stripNonce(got) {
		t.Fatal("unknown triage changed the prompt")
	}
	if enabled || r.Domain == nil || !r.Domain.Routed || len(r.Domain.Experts) != 0 {
		t.Fatalf("record %+v enabled %v", r.Domain, enabled)
	}
}

// TestDomainRouting: only the triaged domains' experts are applied (prompt, documents, capability, vocabulary).
func TestDomainRouting(t *testing.T) {
	var enabledA, enabledB bool
	exps := []Expert{
		{Name: "a", Domains: []string{"x"}, Prompt: "\nSECTION-A\n", Vocab: decide.VocabV03, Enable: func() { enabledA = true },
			Docs: func(context.Context, contract.Symptom) map[string]string {
				return map[string]string{"doc_a": "EVIDENCE-A"}
			}},
		{Name: "b", Domains: []string{"y", "z"}, Prompt: "\nSECTION-B\n", Enable: func() { enabledB = true },
			Docs: func(context.Context, contract.Symptom) map[string]string {
				return map[string]string{"doc_b": "EVIDENCE-B"}
			}},
	}
	p, r, d := runPrompt(t, func(d *Diagnoser) { d.Domain = &DomainExperts{Triage: triageTo("z"), Experts: exps} })
	if strings.Contains(p, "SECTION-A") || strings.Contains(p, "EVIDENCE-A") || !strings.Contains(p, "SECTION-B") || !strings.Contains(p, "EVIDENCE-B") {
		t.Fatal("routing applied the wrong experts")
	}
	if enabledA || !enabledB {
		t.Fatalf("capabilities: a %v b %v", enabledA, enabledB)
	}
	if strings.Contains(p, "node_component") {
		t.Fatal("vocabulary of an expert that was not applied")
	}
	if r.Domain == nil || strings.Join(r.Domain.Experts, ",") != "b" || r.Domain.Triage == nil || r.Domain.Triage.Domains[0] != "z" {
		t.Fatalf("record %+v", r.Domain)
	}
	if d.Domain == nil || d.expertSections != nil || d.Vocab != "" {
		t.Fatal("the shared diagnoser was changed")
	}
	// both domains → both, in configuration order
	p2, r2, _ := runPrompt(t, func(d *Diagnoser) { d.Domain = &DomainExperts{Triage: triageTo("y", "x"), Experts: exps} })
	if i, j := strings.Index(p2, "SECTION-A"), strings.Index(p2, "SECTION-B"); i < 0 || j < i || strings.Join(r2.Domain.Experts, ",") != "a,b" {
		t.Fatalf("both: %v", r2.Domain.Experts)
	}
	if !strings.Contains(p2, "node_component") {
		t.Fatal("expert vocabulary not used")
	}
}

// TestAllExpertsSameAsSwitches: with no triage every expert applies, and the prompt is the one the separate switches
// gives when set by hand (node section + vocab v0.3 + checklist in gate mode).
func TestAllExpertsSameAsSwitches(t *testing.T) {
	disc := mustDisc(t, discDoc)
	switches, _, _ := runPrompt(t, func(d *Diagnoser) {
		d.expertSections, d.Vocab, d.Discriminate, d.DiscriminateMode = []string{NodeExpertPrompt()}, decide.VocabV03, disc, DiscriminateGate
	})
	all, r, _ := runPrompt(t, func(d *Diagnoser) {
		d.DiscriminateMode = DiscriminateGate
		d.Domain = &DomainExperts{Experts: []Expert{
			{Name: "node", Domains: []string{"node"}, Prompt: NodeExpertPrompt(), Vocab: decide.VocabV03},
			{Name: "heap", Domains: []string{"app"}, Discriminate: disc.Only("heap")},
			{Name: "other", Domains: []string{"disk"}, Discriminate: disc.Only("other")},
		}}
	})
	if stripNonce(switches) != stripNonce(all) {
		t.Fatal("all experts differ from the separate switches")
	}
	if r.Domain.Routed || strings.Join(r.Domain.Experts, ",") != "node,heap,other" {
		t.Fatalf("record %+v", r.Domain)
	}
}

// TestDomainChecklistGate: a routed checklist expert gates like the switch does; a group that was not routed does not.
func TestDomainChecklistGate(t *testing.T) {
	disc := mustDisc(t, discDoc)
	run := func(domains ...string) *Run {
		m := scripted(queryHeap, withLabel("a", false), withLabel("a", false))
		d, s := newDiag(t, "INC-1999.json", m)
		d.DiscriminateMode = DiscriminateGate
		d.Domain = &DomainExperts{Triage: triageTo(domains...), Experts: []Expert{
			{Name: "heap", Domains: []string{"app"}, Discriminate: disc.Only("heap")},
			{Name: "other", Domains: []string{"disk"}, Discriminate: disc.Only("other")},
		}}
		r, err := d.Run(context.Background(), s)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if r := run("app"); len(r.DiscGates) != 1 || r.DiscGates[0].Groups[0] != "heap" || r.Diagnosis.Conclusion == nil {
		t.Fatalf("routed: gates %+v", r.DiscGates)
	}
	if r := run("disk"); len(r.DiscGates) != 0 || r.Diagnosis.Conclusion == nil {
		t.Fatalf("not routed: gates %+v", r.DiscGates)
	}
}

func TestDiscriminationOnlyMerge(t *testing.T) {
	d := mustDisc(t, discDoc)
	if d.Only("nope") != nil || (*Discrimination)(nil).Only("heap") != nil {
		t.Fatal("Only of nothing")
	}
	h := d.Only("heap")
	if len(h.Groups) != 1 || h.Groups[0].Name != "heap" || len(h.never) != 1 {
		t.Fatalf("only heap: %+v", h)
	}
	m := h.merge(d.Only("other")).merge(d.Only("heap"))
	if len(m.Groups) != 2 || m.Groups[0].Name != "heap" || len(m.Never) != 1 || len(m.never) != 1 {
		t.Fatalf("merge: %d groups %v never", len(m.Groups), m.Never)
	}
	if (*Discrimination)(nil).merge(nil) != nil || (*Discrimination)(nil).merge(h) != h {
		t.Fatal("nil merge")
	}
	if len(d.Groups) != 2 {
		t.Fatal("Only / merge changed the file")
	}
}
