package server

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
	"github.com/MIERAI/remedy-platform/internal/domain"
)

// DomainConfig: domain diagnosis (remedy.yaml `domain:`; design §6.32; off by default — no section, the
// AI diagnosis is byte for byte as before).
//
//	domain:
//	  triage: true                 # false = every listed expert on every incident (the comparison arm)
//	  experts: [node, lookalike]   # node | lookalike | network | code
//	  checklist: eval/discriminate/k8s-lookalike.yaml   # the look-alike experts' checklists (lookalike)
//	  mode: gate                   # how the checklists are given: gate (default) | prompt | both
type DomainConfig struct {
	Triage    bool     `yaml:"triage"`
	Experts   []string `yaml:"experts"`
	Checklist string   `yaml:"checklist,omitempty"`
	Mode      string   `yaml:"mode,omitempty"`
}

// Domain experts the live platform knows.
const (
	ExpertNode      = "node"      // the node / control-plane section (needs vocab v0.3 for its naming)
	ExpertLookalike = "lookalike" // one expert per checklist group: image-pull, scheduling, admission-quota
	ExpertNetwork   = "network"   // connection errors between services: the caller's address before the path
	ExpertCode      = "code"      // code reading: the live platform has no code source, so a no-op (logged)
)

// checklistDomains: the look-alike checklist groups and the triage domain each serves.
var checklistDomains = map[string]string{"image-pull": domain.Image, "scheduling": domain.Scheduling, "admission-quota": domain.Admission}

func (c *Config) checkDomain() error {
	d := c.Domain
	if d == nil {
		return nil
	}
	if c.AI == nil {
		return fmt.Errorf("domain: needs an ai section")
	}
	if len(d.Experts) == 0 {
		return fmt.Errorf("domain.experts: name at least one of node, lookalike, network, code")
	}
	seen := map[string]bool{}
	for _, e := range d.Experts {
		switch e {
		case ExpertNode:
			if c.VocabOf() != decide.VocabV03 {
				return fmt.Errorf("domain.experts node: names faults with the place node_component, which needs vocab: v0.3")
			}
		case ExpertLookalike:
			if d.Checklist == "" {
				return fmt.Errorf("domain.experts lookalike: needs domain.checklist")
			}
		case ExpertNetwork, ExpertCode:
		default:
			return fmt.Errorf("domain.experts: %q (known: node, lookalike, network, code)", e)
		}
		if seen[e] {
			return fmt.Errorf("domain.experts: %q twice", e)
		}
		seen[e] = true
	}
	switch d.Mode {
	case "", ai.DiscriminateGate, ai.DiscriminatePrompt, ai.DiscriminateBoth:
	default:
		return fmt.Errorf("domain.mode %q: gate | prompt | both", d.Mode)
	}
	if d.Checklist != "" {
		chk, err := ai.LoadDiscrimination(c.Path(d.Checklist))
		if err != nil {
			return fmt.Errorf("domain.checklist: %w", err)
		}
		for _, g := range chk.Groups {
			if _, ok := checklistDomains[g.Name]; !ok {
				return fmt.Errorf("domain.checklist: group %q serves no known domain (known groups: image-pull, scheduling, admission-quota)", g.Name)
			}
		}
	}
	return nil
}

// domainExperts: the experts of the domain section for the live diagnoser (nil = off), and the checklist mode.
func (c *Config) domainExperts() (*ai.DomainExperts, string, error) {
	d := c.Domain
	if d == nil {
		return nil, "", nil
	}
	de := &ai.DomainExperts{}
	for _, e := range d.Experts {
		switch e {
		case ExpertNode:
			// The live platform has no reader of node component states (nodecomponents.Reader is implemented by the
			// replay only), so this expert is the section and the vocabulary; its document appears only when a provider
			// puts it on the symptom.
			de.Experts = append(de.Experts, ai.Expert{Name: e, Domains: []string{domain.Node}, Prompt: ai.NodeExpertPrompt(), Vocab: decide.VocabV03})
		case ExpertNetwork:
			de.Experts = append(de.Experts, ai.Expert{Name: e, Domains: []string{domain.Network}, Prompt: ai.NetworkExpertPrompt()})
		case ExpertLookalike:
			chk, err := ai.LoadDiscrimination(c.Path(d.Checklist))
			if err != nil {
				return nil, "", fmt.Errorf("domain.checklist: %w", err)
			}
			for _, g := range chk.Groups {
				de.Experts = append(de.Experts, ai.Expert{Name: g.Name, Domains: []string{checklistDomains[g.Name]}, Discriminate: chk.Only(g.Name)})
			}
		case ExpertCode:
			slog.Warn("domain.experts code: no code source on the live platform; the code expert does nothing")
		}
	}
	if d.Triage {
		de.Triage = func(_ context.Context, s contract.Symptom) ai.Triaged {
			t := domain.Triage(domain.FromSymptom(s))
			return ai.Triaged{Domains: t.Domains, Reasons: t.Reasons, Signals: t.Signals}
		}
	}
	mode := d.Mode
	if mode == "" {
		mode = ai.DiscriminateGate
	}
	return de, mode, nil
}
