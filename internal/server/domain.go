package server

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/MIERAI/remedy-platform/eval/discriminate"
	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
	"github.com/MIERAI/remedy-platform/internal/domain"
)

// DomainConfig: domain diagnosis (remedy.yaml `domain:`; design §6.32). ON by default whenever an ai section is
// configured: no domain section = the defaults below. `domain: {enabled: false}` turns it off (the AI diagnosis is then
// byte for byte as it was before domain diagnosis).
//
//	domain:
//	  enabled: true                # false = off
//	  triage: true                 # default true; false = every listed expert on every incident (the comparison arm)
//	  experts: [network, lookalike, node]   # default: network, lookalike, and node when vocab is v0.3 or v0.4
//	  checklist: eval/discriminate/k8s-lookalike.yaml   # the look-alike checklists (default: the built-in copy)
//	  mode: gate                   # how the checklists are given: gate (default) | prompt | both
type DomainConfig struct {
	Enabled   *bool    `yaml:"enabled,omitempty"`
	Triage    *bool    `yaml:"triage,omitempty"`
	Experts   []string `yaml:"experts,omitempty"`
	Checklist string   `yaml:"checklist,omitempty"`
	Mode      string   `yaml:"mode,omitempty"`
}

// Domain experts the live platform knows.
const (
	ExpertNode      = "node"      // the node / control-plane section (needs vocab v0.3 or v0.4 for its naming)
	ExpertLookalike = "lookalike" // one expert per checklist group: image-pull, scheduling, admission-quota
	ExpertNetwork   = "network"   // connection errors between services: the caller's address before the path
	ExpertCode      = "code"      // code reading: the live platform has no code source, so a no-op (logged)
)

// builtinChecklist: the look-alike checklists used when domain.checklist is not set: eval/discriminate/k8s-lookalike.yaml,
// embedded by its own package (one source).
var builtinChecklist = discriminate.Lookalike

// domainOn: domain diagnosis applies (an ai section, and not turned off).
func (c *Config) domainOn() bool {
	d := c.Domain
	return c.AI != nil && (d == nil || d.Enabled == nil || *d.Enabled)
}

// domainExpertNames: the configured experts, or the defaults (network, lookalike, and node with vocab v0.3 / v0.4).
func (c *Config) domainExpertNames() []string {
	if d := c.Domain; d != nil && len(d.Experts) > 0 {
		return d.Experts
	}
	out := []string{ExpertNetwork, ExpertLookalike}
	if c.VocabOf().ValidWhere(string(decide.NodeComponent)) {
		out = append(out, ExpertNode)
	}
	return out
}

// domainChecklist: the configured checklist file, or the built-in copy.
func (c *Config) domainChecklist() (*ai.Discrimination, error) {
	if d := c.Domain; d != nil && d.Checklist != "" {
		return ai.LoadDiscrimination(c.Path(d.Checklist))
	}
	return ai.ParseDiscrimination(builtinChecklist)
}

// checklistDomains: the look-alike checklist groups and the triage domain each serves.
var checklistDomains = map[string]string{"image-pull": domain.Image, "scheduling": domain.Scheduling, "admission-quota": domain.Admission}

func (c *Config) checkDomain() error {
	d := c.Domain
	if d == nil {
		return nil
	}
	if d.Enabled != nil && !*d.Enabled {
		return nil
	}
	if c.AI == nil {
		return fmt.Errorf("domain: needs an ai section (or domain: {enabled: false})")
	}
	seen := map[string]bool{}
	for _, e := range d.Experts {
		switch e {
		case ExpertNode:
			if !c.VocabOf().ValidWhere(string(decide.NodeComponent)) {
				return fmt.Errorf("domain.experts node: names faults with the place node_component, which needs vocab: v0.3 or v0.4")
			}
		case ExpertLookalike, ExpertNetwork, ExpertCode:
		default:
			return fmt.Errorf("domain.experts: %q (known: network, lookalike, node, code)", e)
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
	chk, err := c.domainChecklist()
	if err != nil {
		return fmt.Errorf("domain.checklist: %w", err)
	}
	for _, g := range chk.Groups {
		if _, ok := checklistDomains[g.Name]; !ok {
			return fmt.Errorf("domain.checklist: group %q serves no known domain (known groups: image-pull, scheduling, admission-quota)", g.Name)
		}
	}
	return nil
}

// domainExperts: the experts of the domain section for the live diagnoser (nil = off), and the checklist mode.
func (c *Config) domainExperts() (*ai.DomainExperts, string, error) {
	if !c.domainOn() {
		return nil, "", nil
	}
	d := c.Domain
	if d == nil {
		d = &DomainConfig{}
	}
	de := &ai.DomainExperts{}
	for _, e := range c.domainExpertNames() {
		switch e {
		case ExpertNode:
			// The live platform has no reader of node component states (nodecomponents.Reader is implemented by the
			// replay only), so this expert is the section and the vocabulary; its document appears only when a provider
			// puts it on the symptom. Its vocabulary is the configured one when that has node_component (v0.3, v0.4).
			v := c.VocabOf()
			if !v.ValidWhere(string(decide.NodeComponent)) {
				v = decide.VocabV03
			}
			de.Experts = append(de.Experts, ai.Expert{Name: e, Domains: []string{domain.Node}, Prompt: ai.NodeExpertPrompt(), Vocab: v})
		case ExpertNetwork:
			de.Experts = append(de.Experts, ai.Expert{Name: e, Domains: []string{domain.Network}, Prompt: ai.NetworkExpertPrompt()})
		case ExpertLookalike:
			chk, err := c.domainChecklist()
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
	if d.Triage == nil || *d.Triage {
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
