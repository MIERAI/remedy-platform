// Package knowledge: the knowledge base (architecture v2 A4, design §7.6): rules, differential trees and look-alike
// checklists seen as versioned, stateful entries kept as data, separate from the code that evaluates them.
//
// Step 1 (this package today) is a read-only view. It reads the artifacts that exist — rule/v1 files, the diffdx
// trees, the look-alike checklist — and wraps each one in an Entry: version 1, status active, provenance human. It
// changes no file and nothing reads its result while diagnosing: the rule stage, the differential stage and the
// model's checklist load their data exactly as before. Later steps add the envelope to the files, the entry id and
// version to outcomes, and shadow evaluation.
//
// The package is a plugin (internal/arch.Plugins): the kernel does not import it.
package knowledge

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/diffdx"
	"github.com/MIERAI/remedy-platform/internal/rule"
)

// Kinds of entries. Runbook and signature entries are defined by the design but nothing produces them yet.
const (
	KindRule      = contract.KnowledgeRule
	KindTree      = contract.KnowledgeTree
	KindChecklist = contract.KnowledgeChecklist
	KindRunbook   = contract.KnowledgeRunbook
	KindSignature = contract.KnowledgeSignature
)

// Kinds: every kind, in listing order.
var Kinds = []string{KindRule, KindTree, KindChecklist, KindRunbook, KindSignature}

// Statuses. Shadow: evaluated and recorded, never concludes. Active: concludes. Demoted: not evaluated (kept for
// history).
const (
	StatusShadow  = contract.KnowledgeShadow
	StatusActive  = contract.KnowledgeActive
	StatusDemoted = contract.KnowledgeDemoted
)

// Statuses: every status, in listing order.
var Statuses = []string{StatusActive, StatusShadow, StatusDemoted}

// Provenance kinds: written by a human, learned from a model's diagnoses, induced from verified cases.
const (
	ByHuman = contract.KnowledgeByHuman
	ByModel = contract.KnowledgeByModel
	ByCases = contract.KnowledgeByCases
)

// ID prefixes of the entries that are not rules. A tree entry's id is the prefix of its candidates' diagnosis.rule
// (diffdx.RulePrefix + tree + "/" + candidate).
const (
	PrefixTree      = diffdx.RulePrefix
	PrefixChecklist = ai.DiscEntryPrefix
)

// Provenance: where an entry came from.
type Provenance struct {
	By  string // human | model | cases
	Ref string // what it came from: a file, a PR, a model id, the cases
}

// Entry: one knowledge entry.
type Entry struct {
	ID         string
	Kind       string
	Version    int
	Status     string
	Provenance Provenance
	Owner      string // "" = not recorded yet
	Family     string // the fault family: a rule's category, a tree's domain, a checklist group's name
	Source     string // the file it was read from ("builtin:…" for embedded data)
	// Since: when the entry entered its status (the last history line to it); zero = no history. Statistics count
	// verifications and shadow verdicts from then on.
	Since time.Time
	// Body: the parsed artifact (*rule.Compiled, *diffdx.Tree, ai.DiscGroup).
	Body any
}

// Set: entries with unique ids, sorted by kind (Kinds order) then id.
type Set struct {
	Entries []Entry
}

// NewSet checks that ids are unique and sorts.
func NewSet(entries []Entry) (*Set, error) {
	seen := map[string]string{}
	for _, e := range entries {
		if e.ID == "" {
			return nil, fmt.Errorf("knowledge: an entry from %s has no id", e.Source)
		}
		if src, dup := seen[e.ID]; dup {
			return nil, fmt.Errorf("knowledge: entry %q in %s and in %s", e.ID, src, e.Source)
		}
		seen[e.ID] = e.Source
	}
	out := append([]Entry(nil), entries...)
	order := map[string]int{}
	for i, k := range Kinds {
		order[k] = i
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return order[out[i].Kind] < order[out[j].Kind]
		}
		return out[i].ID < out[j].ID
	})
	return &Set{Entries: out}, nil
}

// Get returns the entry with the given id.
func (s *Set) Get(id string) (Entry, bool) {
	for _, e := range s.Entries {
		if e.ID == id {
			return e, true
		}
	}
	return Entry{}, false
}

// Ref: "<id>@<version>", the form outcomes and traces carry (contract 1.3 `entry`).
func (e Entry) Ref() string { return fmt.Sprintf("%s@%d", e.ID, e.Version) }

// EntryOf: the entry behind a diagnosis's conclusion — the rule it names (diagnosis.rule), or the tree of a
// differential candidate (diffdx:<tree>/<candidate> → diffdx:<tree>). "" when none applies: no conclusion, not a
// rule-kind diagnosis (the model, a human, an oracle), a model-free stage that is code (peer-diff, dep-localization), or
// an id not in the set.
func (s *Set) EntryOf(d contract.Diagnosis) string {
	if s == nil || d.Conclusion == nil || d.By != "rule" || d.Rule == "" {
		return ""
	}
	id := d.Rule
	if rest, ok := strings.CutPrefix(id, PrefixTree); ok {
		tree, _, _ := strings.Cut(rest, "/")
		id = PrefixTree + tree
	}
	e, ok := s.Get(id)
	if !ok || e.Kind == KindChecklist {
		return ""
	}
	return e.Ref()
}

// Counts: the number of entries per kind and status.
func (s *Set) Counts() map[string]map[string]int {
	out := map[string]map[string]int{}
	for _, e := range s.Entries {
		if out[e.Kind] == nil {
			out[e.Kind] = map[string]int{}
		}
		out[e.Kind][e.Status]++
	}
	return out
}

// existing: the implicit envelope of an artifact that predates the knowledge base.
func existing(id, kind, family, source string, body any) Entry {
	return Entry{ID: id, Kind: kind, Version: 1, Status: StatusActive, Provenance: Provenance{By: ByHuman, Ref: source},
		Family: family, Source: source, Body: body}
}

// enveloped: the entry as its knowledge/v1 envelope describes it (the parsers checked kind and id); nil = the implicit
// envelope of existing. A provenance without a ref refers to the file; an envelope without a family keeps the derived one.
func enveloped(env *contract.KnowledgeEnvelope, id, kind, family, source string, body any) Entry {
	e := existing(id, kind, family, source, body)
	if env == nil {
		return e
	}
	e.Version, e.Status, e.Owner = env.Version, env.Status, env.Owner
	e.Provenance = Provenance{By: env.Provenance.By, Ref: env.Provenance.Ref}
	if e.Provenance.Ref == "" {
		e.Provenance.Ref = source
	}
	if env.Family != "" {
		e.Family = env.Family
	}
	for _, h := range env.History {
		if h.To == e.Status && h.At.After(e.Since) {
			e.Since = h.At
		}
	}
	return e
}

// FromRules: one entry per rule (id = the rule id, the diagnosis.rule of its conclusions).
func FromRules(rs *rule.Set) []Entry {
	if rs == nil {
		return nil
	}
	out := make([]Entry, 0, len(rs.Rules))
	for _, r := range rs.Rules {
		out = append(out, enveloped(r.Knowledge, r.ID, KindRule, r.Category, r.File, r))
	}
	return out
}

// FromTrees: one entry per tree (id = diffdx:<tree>; its candidates conclude with diffdx:<tree>/<candidate>).
func FromTrees(ts *diffdx.Set) []Entry {
	if ts == nil {
		return nil
	}
	out := make([]Entry, 0, len(ts.Trees))
	for _, t := range ts.Trees {
		out = append(out, enveloped(t.Knowledge, PrefixTree+t.Name, KindTree, t.Domain, t.File(), t))
	}
	return out
}

// FromChecklist: one entry per group of a look-alike checklist (id = lookalike:<group>; each group is one expert).
func FromChecklist(d *ai.Discrimination, source string) []Entry {
	if d == nil {
		return nil
	}
	out := make([]Entry, 0, len(d.Groups))
	for _, g := range d.Groups {
		out = append(out, enveloped(d.Envelope(g.Name), PrefixChecklist+g.Name, KindChecklist, g.Name, source, g))
	}
	return out
}
