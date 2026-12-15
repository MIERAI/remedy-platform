package propose

import (
	"fmt"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/rule"
)

// Mitigation track (design §6.7): a fast, generic change (rollback, scale-out, a larger memory limit)
// that restores service while the cause is worked on. It is proposed before the root fix, through the
// same policies (one PR, dedupe, rejection memory, rate limit, never merged by the platform), with a
// short verify that can only end in mitigated: it never closes the incident.

// Default mitigation verify window: a mitigation has to show its effect fast.
const (
	DefaultMitigationWithin = "2h"
	DefaultMitigationHold   = "15m"
)

// MaxMitigations: mitigations tried per incident. One: a second generic change on top of a first that
// did not help is guesswork; the incident goes on with the root fix (or a human).
const MaxMitigations = 1

// WithMitigationWindow: a mitigation's verify — Mitigation set, within / hold defaulted to the short window.
func WithMitigationWindow(v contract.VerifySpec) contract.VerifySpec {
	if v.Within == "" {
		v.Within = DefaultMitigationWithin
	}
	if v.Hold == "" {
		v.Hold = DefaultMitigationHold
	}
	v.Mitigation = true
	return v
}

// MitigationEligible: whether a diagnosis's mitigation may become a PR, and why not.
func MitigationEligible(d contract.Diagnosis) (bool, string) {
	m := d.Mitigation
	switch {
	case m == nil:
		return false, i18n.T("elig.mit.none")
	case d.Conclusion == nil:
		return false, i18n.T("elig.mit.no-conclusion")
	case d.Conclusion.Layer == contract.L0NoFix:
		return false, i18n.T("elig.mit.l0")
	case m.ReportOnly:
		r := i18n.T("elig.mit.report-only")
		if m.Reason != "" {
			r += ": " + m.Reason
		}
		return false, r
	case m.Fix.Plugin == "" || m.Fix.Op == "":
		return false, i18n.T("elig.mit.no-op")
	}
	// a mitigation the diagnosis itself rules out (hotspot: more replicas do not help) is not proposed
	for _, x := range d.Excludes {
		if ex, ok := excludedBy[x]; ok && ex == m.Fix.Op {
			return false, i18n.T("elig.mit.excluded", x, m.Fix.Op)
		}
	}
	return true, ""
}

// excludedBy: diagnosis excludes (knownExcludes) → the mitigation op they rule out.
var excludedBy = map[string]string{"L1-scale-out": "scale-out", "L1-more-memory": "set-resources"}

// MitigationTried: mitigations already tried for an incident (its Tried entries of the mitigation track).
func MitigationTried(tried []contract.PreviousFix) int {
	n := 0
	for _, t := range tried {
		if t.Track == contract.TrackMitigation {
			n++
		}
	}
	return n
}

// MitigationID: mitigation-<op>/<target>/<change hash> (the op keeps rollback and scale-out of the same
// target apart; '/' becomes '-' in the branch).
func MitigationID(t contract.Target, c contract.FixSpec) string {
	return "mitigation-" + c.Op + "/" + TargetName(t) + "/" + ChangeHash(c)
}

// BuildMitigation turns a diagnosis's mitigation into a proposal of the mitigation track. ErrNoProposal
// (wrapped with the reason) when it is not eligible. The verify spec is the diagnosis's own (rules), else
// the configured default for the op ("*": any op), expanded for the symptom; always Mitigation: true with
// the short window. A mitigation without any verify is still built (the scope check reports it).
func BuildMitigation(incident string, s contract.Symptom, d contract.Diagnosis, defaults map[string]contract.VerifySpec, now time.Time) (contract.Proposal, error) {
	if ok, why := MitigationEligible(d); !ok {
		return contract.Proposal{}, fmt.Errorf("%w: %s", ErrNoProposal, why)
	}
	m, c := d.Mitigation, d.Conclusion
	change := m.Fix
	p := contract.Proposal{
		Schema:    contract.SchemaProposal,
		ID:        MitigationID(ChangedTarget(s, change), change),
		Incident:  incident,
		Diagnosis: contract.DiagnosisRef{By: d.By, Rule: d.Rule, Entry: d.Entry, Model: d.Model, Confidence: c.Confidence},
		Category:  c.Category,
		Where:     c.Where,
		Layer:     c.Layer, // the root's layer (the change itself is always an L1 gitops change)
		Cause:     c.Cause,
		Target:    ChangedTarget(s, change),
		Evidence:  CollectEvidence(d),
		Change:    change,
		Track:     contract.TrackMitigation,
		Why:       m.Why,
		At:        now.UTC(),
	}
	switch {
	case m.Verify != nil:
		v := WithMitigationWindow(*m.Verify)
		p.Verify = &v
	default:
		tmpl, ok := defaults[change.Op]
		if !ok {
			tmpl, ok = defaults["*"]
		}
		if ok {
			v, err := rule.NewVars(s).RenderVerify(tmpl)
			if err != nil {
				return p, fmt.Errorf("%w: %s", ErrNoProposal, i18n.T("elig.mit.verify-expand", err, NoVerifyNote()))
			}
			v = WithMitigationWindow(v)
			p.Verify = &v
		}
	}
	return p, nil
}
