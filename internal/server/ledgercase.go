package server

import (
	"context"
	"fmt"
	"maps"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/ledger"
)

// outcomeCase (ledger.cases): the case recorded with an outcome — the incident's symptom as the diagnoser saw it
// (after the context providers: the platform's facts are its remedy_* labels), marked with the instance's data class
// (ledger.AnnotationDataClass). No expectation: the case does not claim what the right answer was; the outcome says
// what happened. nil when the switch is off or the incident cannot be read (the outcome is recorded without it).
func (s *Server) outcomeCase(ctx context.Context, r *Report, o contract.Outcome) *contract.Case {
	if !s.o.LedgerCases {
		return nil
	}
	inc, err := s.d.Store.GetIncident(ctx, o.Incident)
	if err != nil || inc == nil {
		r.fail(fmt.Errorf("ledger case %s: %v", o.Incident, err))
		return nil
	}
	sy := inc.Symptom
	sy.Annotations = maps.Clone(sy.Annotations)
	if sy.Annotations == nil {
		sy.Annotations = map[string]string{}
	}
	sy.Annotations[ledger.AnnotationDataClass] = s.o.DataClass
	return &contract.Case{Schema: contract.SchemaCase, ID: o.Incident, Note: i18n.T("srv.ledger-case"),
		Symptom: sy, Recorded: map[string]contract.Recorded{}}
}
