package server

// Glue of the default admission policy (internal/cascade; architecture v2 step A5): the loop's options → the policy.
// Not the kernel: the kernel sees only admission.Policy.

import (
	"github.com/MIERAI/remedy-platform/internal/admission"
	"github.com/MIERAI/remedy-platform/internal/cascade"
)

// AnnotationHeldBy: the root incident a pure service-level incident was held for (set on its first hold).
const AnnotationHeldBy = admission.AnnotationHeldBy

// AnnotationCorrelatedWith: on a sibling's symptom: the lead incident whose diagnosis it shares.
const AnnotationCorrelatedWith = cascade.AnnotationCorrelatedWith

// Cascade: Options.Cascade (cascade.Options).
type Cascade = cascade.Options

// admissionPolicy: Deps.Admission, else the cascade policy of the options.
func (s *Server) admissionPolicy() admission.Policy {
	if s.d.Admission != nil {
		return s.d.Admission
	}
	return &cascade.Policy{Cascade: s.o.Cascade, Settle: s.o.Settle, ReportOnly: s.o.ReportOnly}
}
