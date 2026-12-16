// Package admission: the kernel's side of the intake extension point (architecture v2 §4 "进口", step A5). Each pass
// (and each re-scan while diagnoses run) the loop hands the incidents waiting for a diagnosis to an admission Policy,
// a plugin; the policy decides — reading the store, never writing it — which are diagnosed now and in which order,
// which wait (and for whom), and which end without a diagnosis of their own. The loop applies the decisions (store
// writes, the pass report) and calls the diagnoser. Ordering root causes first, holding a cascade's downstream
// incidents and sharing one diagnosis among one workload's alerts are a policy's business (internal/cascade).
package admission

import (
	"context"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// Incident states (design §6.4): the loop's state machine; a policy reads them.
const (
	StateOpen         = "open"
	StateDiagnosing   = "diagnosing"
	StateDiagnosed    = "diagnosed"
	StateProposed     = "proposed"
	StatePROpen       = "pr-open"
	StateMerged       = "merged"
	StateVerifying    = "verifying"
	StateResolved     = "resolved"
	StateNotEffective = "not-effective"
	StateRejected     = "rejected"
	StateReportOnly   = "report-only"
	StateNoFix        = "no-fix"
	StateMitigated    = "mitigated" // never stored: a mitigated incident continues with its root track
)

// AnnotationHeldBy: on a held incident's symptom: the incident it was held for (set on its first hold; the loop reads
// it after the hold: a released incident whose fix is the root's own is bound to the root's outcome).
const AnnotationHeldBy = "remedy.held_by"

// AnnotationDeadLetter: on a parked incident's symptom ("<step>:<cause>"): its steps failed too often (a dead-letter
// policy, internal/deadletter); report only for a human, never proposed.
const AnnotationDeadLetter = "remedy.dead_letter"

// DeadLettered: inc was parked as a dead letter.
func DeadLettered(inc port.Incident) bool { return inc.Symptom.Annotations[AnnotationDeadLetter] != "" }

// SourceCorrelated: the prefix of contract.Diagnosis.Source of a diagnosis shared from another incident
// ("correlated:<incident id>"): no model call, no fix of its own, never reported on its own.
const SourceCorrelated = "correlated:"

// Correlated: inc carries a diagnosis shared from another incident.
func Correlated(inc port.Incident) bool {
	return inc.Diagnosis != nil && strings.HasPrefix(inc.Diagnosis.Source, SourceCorrelated)
}

// FromCompleteScanner: the symptom came from a scanner that reports every firing alert (an alert it no longer
// reports has cleared).
func FromCompleteScanner(s contract.Symptom) bool { return s.Source == "prometheus-alerts" }

// Reader: the store as a policy sees it: read only (port.Store satisfies it).
type Reader interface {
	GetIncident(ctx context.Context, id string) (*port.Incident, error)
	ListByState(ctx context.Context, states ...string) ([]port.Incident, error)
}

// Scan: what the latest intake saw. Complete: every complete scanner answered (and there is one): a fingerprint not
// in Active has cleared.
type Scan struct {
	Active   map[string]bool
	Complete bool
}

// Cleared: inc's alert is known to have cleared.
func (sc Scan) Cleared(inc port.Incident) bool {
	return sc.Complete && FromCompleteScanner(inc.Symptom) && !sc.Active[inc.Symptom.Fingerprint]
}

// Input: one admission round. Todo: the open and diagnosing incidents not started in this pass.
type Input struct {
	Todo []port.Incident
	Scan Scan
	Now  time.Time
}

// Action: what becomes of one incident in this round.
type Action int

// Actions.
const (
	Diagnose Action = iota // diagnosed now, in the order of the decisions
	Wait                   // not now (e.g. not settled yet); nothing written
	Hold                   // waits for By; Incident written when Changed
	Close                  // ends without a diagnosis of its own: Incident (state, diagnosis, annotations) written
)

// Decision: one incident's.
type Decision struct {
	Incident port.Incident
	Action   Action
	By       string // Hold: the incident it waits for
	Changed  bool   // Hold: Incident differs from the stored one (an annotation)
	// Close: Outcome "" = closed with no outcome record (its alert cleared before a diagnosis); otherwise the outcome
	// state the loop records, with Note.
	Outcome string
	Note    string
}

// Policy: the intake extension point's admission policy.
type Policy interface {
	// Admit: one decision per incident of in.Todo; the ones to diagnose in the order to diagnose them.
	Admit(ctx context.Context, st Reader, in Input) ([]Decision, error)
	// Release: incidents an earlier round closed that are to be diagnosed after all (written back as returned; e.g. a
	// sibling whose lead ended while its own alert still fires).
	Release(ctx context.Context, st Reader, in Input) ([]port.Incident, error)
}
