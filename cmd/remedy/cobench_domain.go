package main

import (
	"context"

	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/context/nodecomponents"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
	"github.com/MIERAI/remedy-platform/internal/domain"
	"github.com/MIERAI/remedy-platform/internal/source/toolreplay"
)

// cobenchDomain: --domain (routed) / --all-experts.
type cobenchDomain struct {
	routed    bool
	checklist *ai.Discrimination
}

// cobenchExpertNames: the experts cobench offers, in the order they are applied.
var cobenchExpertNames = []string{"node", "image-pull", "scheduling", "admission-quota", "code"}

// experts: the domain experts for one case. They are the four improvement items' pieces behind one interface:
//
//	node             item 2: the node_components document (platform-read component states), the node section, vocab v0.3
//	image-pull,      item 3: the look-alike checklist group of the domain, gate mode
//	scheduling,
//	admission-quota
//	code             item 4: the replay source's code reading (line-numbered pages, whole-service search) and its
//	                 query-language section
//
// Item 1 (the answer-field reminder) is a format fix, not a domain: it stays its own switch (--extra-reminder).
func (c *cobenchDomain) experts(src *toolreplay.Source, ns string, r *cobenchCase) *ai.DomainExperts {
	exps := []ai.Expert{cobenchNodeExpert(src, r)}
	for _, g := range []struct{ name, dom string }{{"image-pull", domain.Image}, {"scheduling", domain.Scheduling}, {"admission-quota", domain.Admission}} {
		if d := c.checklist.Only(g.name); d != nil {
			exps = append(exps, ai.Expert{Name: g.name, Domains: []string{g.dom}, Discriminate: d})
		}
	}
	exps = append(exps, ai.Expert{Name: "code", Domains: []string{domain.App}, Enable: func() { src.CodePath = true }})
	de := &ai.DomainExperts{Experts: exps}
	if c.routed {
		de.Triage = func(context.Context, contract.Symptom) ai.Triaged {
			t := domain.Triage(cobenchSignals(src, ns))
			return ai.Triaged{Domains: t.Domains, Reasons: t.Reasons, Signals: t.Signals}
		}
	}
	return de
}

// cobenchNodeExpert: the node and control-plane expert over the replay: its section, vocabulary v0.3 and the
// node_components document (components: the ones the benchmark's status tool documents). r.NodeDoc records the
// document given.
func cobenchNodeExpert(src *toolreplay.Source, r *cobenchCase) ai.Expert {
	return ai.Expert{Name: "node", Domains: []string{domain.Node}, Prompt: ai.NodeExpertPrompt(), Vocab: decide.VocabV03,
		Docs: func(ctx context.Context, _ contract.Symptom) map[string]string {
			p := &nodecomponents.Provider{R: replayNodes{src}, NodeComponents: []string{"kubelet", "containerd", "kube-proxy"},
				ControlPlaneComponents: []string{"kube-scheduler"}}
			doc := p.Document(ctx)
			r.NodeDoc = doc
			return map[string]string{nodecomponents.DocName: doc}
		}}
}

// replayNodes: nodecomponents.Reader over the recorded tool outputs.
type replayNodes struct{ s *toolreplay.Source }

func (r replayNodes) Nodes(context.Context) ([]nodecomponents.Node, error) {
	rows, err := r.s.NodeRows()
	out := make([]nodecomponents.Node, 0, len(rows))
	for _, n := range rows {
		out = append(out, nodecomponents.Node{Name: n.Name, Status: n.Status, Roles: n.Roles})
	}
	return out, err
}

func (r replayNodes) ComponentStatus(_ context.Context, node, component string) (string, error) {
	return r.s.NodeServiceStatus(node, component)
}

// cobenchDomainSummary: how often each expert was applied, and how often the triage named no domain.
func cobenchDomainSummary(rs []cobenchCase) map[string]int {
	out := map[string]int{}
	for _, r := range rs {
		if r.Domain == nil {
			continue
		}
		if len(r.Domain.Experts) == 0 {
			out["(none)"]++
		}
		for _, e := range r.Domain.Experts {
			out[e]++
		}
	}
	return out
}
