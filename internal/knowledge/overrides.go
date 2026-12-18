package knowledge

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// SchemaOverrides: the override file (remedy.yaml knowledge.overrides): a lab lowers the status of entries it does not
// own (the product's) without editing their files. Overrides may only lower a status (active → shadow → demoted).
//
//	schema: knowledge-overrides/v1
//	overrides:
//	  - {id: <entry id>, status: shadow | demoted, reason: <why>, date: YYYY-MM-DD}
//	    (with knowledge_policy.dormant, a demoted line also names replacement: <entry id> | none)
const SchemaOverrides = "knowledge-overrides/v1"

// Override: one entry's lowered status, with why and when.
type Override struct {
	ID     string `yaml:"id"`
	Status string `yaml:"status"`
	Reason string `yaml:"reason"`
	Date   string `yaml:"date"`
	// Replacement: a demotion's stand-in (knowledge_policy.dormant; CheckReplacements).
	Replacement string `yaml:"replacement,omitempty"`
}

// CheckReplacements (knowledge_policy.dormant): every override to demoted names its replacement — "none", or an entry of
// set (overrides applied) that is active or shadow, of the same family, and not itself demoted.
func CheckReplacements(ovs []Override, set *Set) error {
	for _, o := range ovs {
		switch {
		case o.Status != StatusDemoted:
			if o.Replacement != "" {
				return fmt.Errorf("knowledge override %s: replacement only goes with status demoted", o.ID)
			}
			continue
		case o.Replacement == "":
			return fmt.Errorf("knowledge override %s: a demotion names its replacement (an entry id or %s; knowledge_policy.dormant)", o.ID, contract.ReplacementNone)
		case o.Replacement == contract.ReplacementNone:
			continue
		}
		e, _ := set.Get(o.ID)
		r, ok := set.Get(o.Replacement)
		switch {
		case !ok:
			return fmt.Errorf("knowledge override %s: replacement %q is no entry", o.ID, o.Replacement)
		case r.Status == StatusDemoted || r.ID == o.ID:
			return fmt.Errorf("knowledge override %s: replacement %s is %s", o.ID, r.ID, r.Status)
		case r.Family != e.Family:
			return fmt.Errorf("knowledge override %s: replacement %s is of family %q, not %q", o.ID, r.ID, r.Family, e.Family)
		}
	}
	return nil
}

type overridesFile struct {
	Schema    string     `yaml:"schema"`
	Overrides []Override `yaml:"overrides"`
}

// rank: how far a status is from active (an override may only raise it).
var rank = map[string]int{StatusActive: 0, StatusShadow: 1, StatusDemoted: 2}

// LoadOverrides reads an override file. Every line needs an id, a known status, a reason and a date; an id appears
// once.
func LoadOverrides(path string) ([]Override, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f overridesFile
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if f.Schema != SchemaOverrides {
		return nil, fmt.Errorf("%s: schema %q (want %s)", path, f.Schema, SchemaOverrides)
	}
	seen := map[string]bool{}
	for i, o := range f.Overrides {
		_, known := rank[o.Status]
		_, dateErr := time.Parse(time.DateOnly, o.Date)
		switch {
		case o.ID == "":
			return nil, fmt.Errorf("%s: override %d: no id", path, i+1)
		case seen[o.ID]:
			return nil, fmt.Errorf("%s: %s overridden twice", path, o.ID)
		case !known:
			return nil, fmt.Errorf("%s: %s: status %q (want one of %v)", path, o.ID, o.Status, Statuses)
		case strings.TrimSpace(o.Reason) == "":
			return nil, fmt.Errorf("%s: %s: no reason", path, o.ID)
		case dateErr != nil:
			return nil, fmt.Errorf("%s: %s: date %q (want YYYY-MM-DD)", path, o.ID, o.Date)
		}
		seen[o.ID] = true
	}
	return f.Overrides, nil
}

// Apply lowers the status of the overridden entries in place. An id not in the set, or an override that would raise
// a status (demoted → shadow, anything → active above its current status), is refused and nothing is changed.
// Strict: an id the set lacks is an error; else it is skipped (a set that is a part of the checked one).
func (s *Set) Apply(ovs []Override, strict bool) error {
	idx := map[string]int{}
	for i, e := range s.Entries {
		idx[e.ID] = i
	}
	for _, o := range ovs {
		i, ok := idx[o.ID]
		switch {
		case !ok && strict:
			return fmt.Errorf("knowledge override: unknown entry %q", o.ID)
		case ok && rank[o.Status] < rank[s.Entries[i].Status]:
			return fmt.Errorf("knowledge override: %s is %s; an override may only lower a status, not set %s", o.ID, s.Entries[i].Status, o.Status)
		}
	}
	for _, o := range ovs {
		if i, ok := idx[o.ID]; ok {
			s.Entries[i].Status = o.Status
		}
	}
	return nil
}

// StatusOf: the entry behind d's conclusion (EntryOf) and its status; "", "" when none applies.
func (s *Set) StatusOf(d contract.Diagnosis) (ref, status string) {
	ref = s.EntryOf(d)
	if ref == "" {
		return "", ""
	}
	e, _ := s.Get(ref[:strings.LastIndexByte(ref, '@')])
	return ref, e.Status
}
