package propose

import (
	"context"
	"math"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// DefaultMaxPRsPerDay: PRs per target repo per 24h.
const DefaultMaxPRsPerDay = 3

// DefaultTolerance: relative change under which evidence counts as "not significantly changed".
const DefaultTolerance = 0.2

// FindOpen (dedupe): the open PR of this proposal, or nil.
func FindOpen(ctx context.Context, f port.Forge, repo, id string) (*port.PR, error) {
	pr, err := f.FindByBranch(ctx, repo, Branch(id))
	if err != nil || pr == nil || pr.State != "open" {
		return nil, err
	}
	return pr, nil
}

// EvidenceSimilar: every numeric evidence value now is within ±tol (relative) of the value with the
// same name at rejection time. A numeric value with no counterpart counts as changed. Non-numeric
// evidence is ignored.
func EvidenceSimilar(then, now []contract.Evidence, tol float64) bool {
	old := map[string]float64{}
	for _, e := range then {
		if e.Value != nil {
			old[e.Name] = *e.Value
		}
	}
	for _, e := range now {
		if e.Value == nil {
			continue
		}
		o, ok := old[e.Name]
		if !ok {
			return false
		}
		v := *e.Value
		if math.IsNaN(v) || math.IsNaN(o) {
			return false
		}
		if o == 0 {
			if v != 0 {
				return false
			}
			continue
		}
		if math.Abs(v-o) > tol*math.Abs(o)*(1+1e-9) { // tolerance for float rounding at the edge
			return false
		}
	}
	return true
}

// Rejection: what the rejection memory knows about a proposal id.
type Rejection struct {
	Found  bool
	Skip   bool // evidence not significantly changed → do not propose again
	Reason string
	At     time.Time
}

// CheckRejection (rejection memory, design §6.2).
func CheckRejection(ctx context.Context, s port.Store, p contract.Proposal, tol float64) (Rejection, error) {
	reason, ev, at, found, err := s.GetRejection(ctx, p.ID)
	if err != nil || !found {
		return Rejection{}, err
	}
	return Rejection{Found: true, Skip: EvidenceSimilar(ev, p.Evidence, tol), Reason: reason, At: at}, nil
}

// RecordRejection stores a closed PR's reason and the proposal's evidence (call when a PR is closed
// without merging).
func RecordRejection(ctx context.Context, s port.Store, p contract.Proposal, pr port.PR, now time.Time) error {
	at := now
	if pr.ClosedAt != nil {
		at = *pr.ClosedAt
	}
	return s.PutRejection(ctx, p.ID, pr.Reason, p.Evidence, at)
}

// RateLimit: whether another PR may be opened for repo now (fewer than max in the last 24h).
func RateLimit(ctx context.Context, s port.Store, repo string, now time.Time, max int) (bool, int, error) {
	if max <= 0 {
		max = DefaultMaxPRsPerDay
	}
	n, err := s.CountPRsSince(ctx, repo, now.Add(-24*time.Hour))
	if err != nil {
		return false, 0, err
	}
	return n < max, n, nil
}
