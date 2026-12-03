// Package casesrc: a port.Source that answers from a recorded case/v1 (offline replay of rules and AI
// diagnosis, design §4.1). Lookup order: by evidence name, then by the exact query string. A query the
// case did not record is an error, so tests notice when a rule's query drifts from what was recorded.
package casesrc

import (
	"context"
	"fmt"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// Name: the source name this package reports.
const Name = "case"

// Source answers queries from one case.
type Source struct {
	c *contract.Case
}

func New(c *contract.Case) *Source { return &Source{c: c} }

func (s *Source) Name() string { return Name }

// Query: by name first (the recorded query, when present, must equal the executed one), then by the
// exact query string among all recorded entries.
func (s *Source) Query(_ context.Context, q port.Query) (port.Result, error) {
	if q.Name != "" {
		if r, ok := s.c.Recorded[q.Name]; ok {
			if (r.Query == "" || r.Query == q.Expr) && (r.Source == "" || r.Source == q.Source) {
				return result(r), nil
			}
		}
	}
	if r, ok := s.c.Recorded[q.Expr]; ok && (r.Source == "" || r.Source == q.Source) {
		return result(r), nil
	}
	for _, r := range s.c.Recorded {
		if r.Query != "" && r.Query == q.Expr && (r.Source == "" || r.Source == q.Source) {
			return result(r), nil
		}
	}
	if r, ok := s.c.Recorded[q.Name]; ok && q.Name != "" {
		return port.Result{}, fmt.Errorf("case %s: evidence %q: recorded query %q (source %q) differs from the executed %q (source %q)",
			s.c.ID, q.Name, r.Query, r.Source, q.Expr, q.Source)
	}
	return port.Result{}, fmt.Errorf("case %s: no recorded result for evidence %q / query %q (source %q)", s.c.ID, q.Name, q.Expr, q.Source)
}

func result(r contract.Recorded) port.Result {
	res := port.Result{Text: r.Text}
	if r.Value != nil {
		v := *r.Value
		res.Value = &v
		res.Series = 1
	}
	return res
}

// Sources: a port.Sources that serves every source name from the case (in a replay all evidence, from
// whatever source, was recorded into the same case).
type Sources struct{ S *Source }

func NewSources(c *contract.Case) Sources { return Sources{New(c)} }

func (r Sources) Get(string) (port.Source, bool) { return r.S, true }
