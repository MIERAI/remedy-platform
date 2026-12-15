package contract

import (
	"fmt"
	"time"
)

// SchemaKnowledge: the envelope of a knowledge entry (architecture v2 A4, design §7.6).
const SchemaKnowledge = "knowledge/v1"

// Knowledge entry kinds.
const (
	KnowledgeRule      = "rule"
	KnowledgeTree      = "tree"
	KnowledgeChecklist = "checklist"
	KnowledgeRunbook   = "runbook"
	KnowledgeSignature = "signature"
)

// Knowledge entry statuses. Shadow: evaluated and recorded, never concludes. Active: concludes. Demoted: not evaluated
// (kept for history).
const (
	KnowledgeShadow  = "shadow"
	KnowledgeActive  = "active"
	KnowledgeDemoted = "demoted"
)

// Knowledge provenance: written by a human, learned from a model's diagnoses, induced from verified cases.
const (
	KnowledgeByHuman = "human"
	KnowledgeByModel = "model"
	KnowledgeByCases = "cases"
)

// KnowledgeEnvelope: the knowledge/v1 envelope a knowledge file carries next to its body under the key `knowledge`
// (a rule document, a differential tree; a look-alike checklist carries one per group). Optional: a file without it is
// an active, version 1 entry written by a human. The envelope describes the entry; the body is what is evaluated.
type KnowledgeEnvelope struct {
	Schema     string              `json:"schema" yaml:"schema"` // knowledge/v1
	ID         string              `json:"id" yaml:"id"`
	Kind       string              `json:"kind" yaml:"kind"`
	Version    int                 `json:"version" yaml:"version"`
	Status     string              `json:"status" yaml:"status"`
	Provenance KnowledgeProvenance `json:"provenance" yaml:"provenance"`
	Owner      string              `json:"owner,omitempty" yaml:"owner,omitempty"`
	Family     string              `json:"family,omitempty" yaml:"family,omitempty"` // the fault family
	// Screening: the result of the screening against look-alike, control and past cases (empty until screened).
	Screening *KnowledgeScreening `json:"screening,omitempty" yaml:"screening,omitempty"`
	// History: the status changes, oldest first.
	History []KnowledgeTransition `json:"history,omitempty" yaml:"history,omitempty"`
}

// KnowledgeProvenance: where an entry came from.
type KnowledgeProvenance struct {
	By  string `json:"by" yaml:"by"`                       // human | model | cases
	Ref string `json:"ref,omitempty" yaml:"ref,omitempty"` // a PR, a model id, the cases
}

// KnowledgeScreening: the screening of a candidate entry.
type KnowledgeScreening struct {
	Corpus     string `json:"corpus,omitempty" yaml:"corpus,omitempty"` // digest of the replay corpus
	WrongFires int    `json:"wrong_fires,omitempty" yaml:"wrong_fires,omitempty"`
	Report     string `json:"report,omitempty" yaml:"report,omitempty"`
}

// KnowledgeTransition: one status change.
type KnowledgeTransition struct {
	To  string    `json:"to" yaml:"to"`
	At  time.Time `json:"at" yaml:"at"`
	Why string    `json:"why,omitempty" yaml:"why,omitempty"`
	PR  string    `json:"pr,omitempty" yaml:"pr,omitempty"`
}

// Check: the envelope is a knowledge/v1 envelope of the entry kind / id it is attached to.
func (e *KnowledgeEnvelope) Check(kind, id string) error {
	switch {
	case e.Schema != SchemaKnowledge:
		return fmt.Errorf("knowledge: schema %q (want %s)", e.Schema, SchemaKnowledge)
	case e.Kind != kind:
		return fmt.Errorf("knowledge %s: kind %q (want %s)", id, e.Kind, kind)
	case e.ID != id:
		return fmt.Errorf("knowledge: id %q on %s %q", e.ID, kind, id)
	case e.Version < 1:
		return fmt.Errorf("knowledge %s: version %d (want ≥ 1)", id, e.Version)
	case e.Status != KnowledgeActive && e.Status != KnowledgeShadow && e.Status != KnowledgeDemoted:
		return fmt.Errorf("knowledge %s: status %q (want active, shadow or demoted)", id, e.Status)
	case e.Provenance.By != KnowledgeByHuman && e.Provenance.By != KnowledgeByModel && e.Provenance.By != KnowledgeByCases:
		return fmt.Errorf("knowledge %s: provenance.by %q (want human, model or cases)", id, e.Provenance.By)
	}
	for i, h := range e.History {
		if h.To != KnowledgeActive && h.To != KnowledgeShadow && h.To != KnowledgeDemoted {
			return fmt.Errorf("knowledge %s: history[%d].to %q", id, i, h.To)
		}
	}
	return nil
}
