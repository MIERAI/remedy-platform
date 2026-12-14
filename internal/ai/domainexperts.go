package ai

import (
	"context"
	"maps"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
)

// Domain diagnosis (design: domain diagnosis spec v1; Diagnoser.Domain, off by default): a triage names the domains of
// an incident before the model starts, and only the experts of those domains are applied to the run. An expert is
//
//	evidence       documents the platform reads itself (read-only, bounded) — the model is not left to remember them
//	prompt         a system-prompt section: how that evidence reads and how faults of the domain are named
//	vocabulary     the where vocabulary its naming needs (optional)
//	checklist      look-alike checklists of the domain (optional; with the gate mode, also the answer check: an
//	               accepted conclusion of the domain's family is sent back once with them)
//	capability     a per-incident capability of a source (optional; e.g. a replay source's code reading)
//
// Without a triage (Triage nil) every expert applies: the "all experts" arm that routing is compared with.

// Expert: one domain expert.
type Expert struct {
	Name string
	// Domains: the triage domains it serves (domain.Node, ...).
	Domains []string
	// Docs: the evidence documents it adds (nil = none). Read-only and bounded by the implementation; a failure to
	// read is written into the document, never hidden.
	Docs func(ctx context.Context, s contract.Symptom) map[string]string
	// Prompt: its system-prompt section ("" = none).
	Prompt string
	// Vocab: the where vocabulary it needs ("" = the diagnoser's).
	Vocab decide.Vocab
	// Discriminate: its look-alike checklists (nil = none); merged with the other applied experts' and given in
	// Diagnoser.DiscriminateMode ("" = prompt).
	Discriminate *Discrimination
	// Enable: switches a per-incident capability on (nil = none). Called before the run, on the run's goroutine; it
	// must only touch state that belongs to this incident.
	Enable func()
}

// Triaged: the triage of one incident (domain.Result in the shape this package records).
type Triaged struct {
	Domains []string `json:"domains"`
	Reasons []string `json:"reasons,omitempty"`
	Signals []string `json:"signals,omitempty"`
}

// DomainExperts: Diagnoser.Domain.
type DomainExperts struct {
	// Triage: the incident's domains; nil = every expert applies (no routing).
	Triage func(ctx context.Context, s contract.Symptom) Triaged
	// Experts: the experts that may be applied.
	Experts []Expert
}

// DomainRecord: what domain diagnosis did in one run (Run.Domain).
type DomainRecord struct {
	// Routed: false = every expert was applied (no triage).
	Routed  bool     `json:"routed"`
	Triage  *Triaged `json:"triage,omitempty"`
	Experts []string `json:"experts"` // the experts applied, in configuration order ([] = none: the generic path)
}

// select: the experts the triage routes to (every expert without a triage).
func (de *DomainExperts) selectFor(ctx context.Context, s contract.Symptom) ([]Expert, DomainRecord) {
	rec := DomainRecord{Experts: []string{}}
	if de.Triage == nil {
		for _, e := range de.Experts {
			rec.Experts = append(rec.Experts, e.Name)
		}
		return de.Experts, rec
	}
	t := de.Triage(ctx, s)
	rec.Routed, rec.Triage = true, &t
	want := map[string]bool{}
	for _, d := range t.Domains {
		want[d] = true
	}
	var out []Expert
	for _, e := range de.Experts {
		for _, d := range e.Domains {
			if want[d] {
				out = append(out, e)
				rec.Experts = append(rec.Experts, e.Name)
				break
			}
		}
	}
	return out, rec
}

// runDomain: the run with the routed experts applied to a copy of the diagnoser (the receiver is not changed: one
// diagnoser serves concurrent incidents).
func (d *Diagnoser) runDomain(ctx context.Context, s contract.Symptom) (*Run, error) {
	experts, rec := d.Domain.selectFor(ctx, s)
	dd := *d
	dd.Domain = nil
	var extraDocs map[string]string
	var disc *Discrimination
	for _, e := range experts {
		if e.Docs != nil {
			if extraDocs == nil {
				extraDocs = map[string]string{}
			}
			maps.Copy(extraDocs, e.Docs(ctx, s))
		}
		if e.Prompt != "" {
			dd.expertSections = append(append([]string(nil), dd.expertSections...), e.Prompt)
		}
		if e.Vocab != "" {
			dd.Vocab = e.Vocab
		}
		if e.Discriminate != nil {
			disc = disc.merge(e.Discriminate)
		}
		if e.Enable != nil {
			e.Enable()
		}
	}
	if disc != nil {
		dd.Discriminate = d.Discriminate.merge(disc)
	}
	if extraDocs != nil {
		base := d.Docs
		dd.Docs = func(s contract.Symptom) map[string]string {
			m := map[string]string{}
			if base != nil {
				maps.Copy(m, base(s))
			}
			maps.Copy(m, extraDocs)
			return m
		}
	}
	run, err := dd.Run(ctx, s)
	if run != nil {
		run.Domain = &rec
	}
	return run, err
}

// expertPrompt: the applied experts' sections ("" without any).
func expertPrompt(sections []string) string { return strings.Join(sections, "") }

// merge: d and o together (groups by name, d's first; never patterns of both). nil-safe; neither is changed.
func (d *Discrimination) merge(o *Discrimination) *Discrimination {
	switch {
	case d == nil:
		return o
	case o == nil:
		return d
	}
	out := &Discrimination{Version: d.Version}
	seenNever := map[string]bool{}
	for _, x := range []*Discrimination{d, o} {
		for i, n := range x.Never {
			if !seenNever[n] {
				seenNever[n] = true
				out.Never = append(out.Never, n)
				out.never = append(out.never, x.never[i])
			}
		}
	}
	seen := map[string]bool{}
	for _, x := range []*Discrimination{d, o} {
		for _, g := range x.Groups {
			if !seen[g.Name] {
				seen[g.Name] = true
				out.Groups = append(out.Groups, g)
			}
		}
	}
	return out
}

// Only: the checklists of the named groups (with the file's never patterns); nil when none of them is in the file.
func (d *Discrimination) Only(names ...string) *Discrimination {
	if d == nil {
		return nil
	}
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	out := &Discrimination{Version: d.Version, Never: d.Never, never: d.never}
	for _, g := range d.Groups {
		if want[g.Name] {
			out.Groups = append(out.Groups, g)
		}
	}
	if len(out.Groups) == 0 {
		return nil
	}
	return out
}

// NodeExpertPrompt: the node and control-plane expert's section (the text Diagnoser.NodeExpert gives).
func NodeExpertPrompt() string { return nodeExpertSection }
