package learn

import (
	"context"
	"strconv"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/diagnose"
	"github.com/MIERAI/remedy-platform/internal/rule"
	"github.com/MIERAI/remedy-platform/internal/source/bundle"
)

// subject: one incident as learn evaluates a drafted rule on it — its symptom and the sources the rule's evidence is
// queried from: its bundle (the default) or, for symptom evidence, nothing but the symptom itself (literal evidence is
// resolved by the engine).
type subject struct {
	id      string
	symptom contract.Symptom
	sources ai.SourceMap
	b       *bundle.Bundle // bundle evidence; nil for symptom evidence
}

// pool: the cases a draft is validated and screened on. facts: symptom evidence (facts.go), with each case's truth
// (knowledge.TruthOf of its latest outcome, "" = unknown) and the category its latest outcome names.
type pool struct {
	subj  map[string]subject
	ids   []string // sorted
	facts bool
	truth map[string]string
	named map[string]string
}

func bundleSubject(b *bundle.Bundle) subject {
	return subject{id: b.ID, symptom: b.Symptom(), sources: ai.SourceMap{bundle.SourceName: b.Source()}, b: b}
}

// eval: one evidence's value on this incident, for the shipped replay case.
func (s subject) eval(e contract.RuleEvidence) (*float64, string, error) {
	if s.b != nil {
		res, err := s.b.Eval(e.Query)
		if err != nil {
			return nil, "", err
		}
		return res.Value, res.Text, nil
	}
	q, err := rule.NewVars(s.symptom).ExpandQuery(e.Query)
	if err != nil {
		return nil, "", err
	}
	q = strings.TrimSpace(q)
	if v, err := strconv.ParseFloat(q, 64); err == nil {
		return &v, "", nil
	}
	return nil, q, nil
}

// firing: whether the existing rules conclude a category on a case, replayed on the case's own subject (its bundle,
// or its recorded symptom): the id of the rule whose conclusion it is, "" = none (also when the case is not in the
// pool, or the replay fails: a rule that cannot be evaluated there did not fire).
func (pl pool) firing(ctx context.Context, set *rule.Set) func(id, category string) string {
	return func(id, category string) string {
		sub, ok := pl.subj[id]
		if !ok || set == nil {
			return ""
		}
		eng := &diagnose.Engine{Rules: set, Sources: sub.sources}
		d, _, err := eng.Trace(ctx, sub.symptom)
		if err != nil || d.Rule == "" || d.Conclusion == nil || d.Conclusion.Category != category {
			return ""
		}
		return d.Rule
	}
}
