// Package policy: the kernel's one safety gate (architecture v2 A3, design §7.4). Every change the platform may
// propose passes Check right before it is proposed — after the diagnosis, after a revision of a refused change and
// when a deferred proposal is proposed again — whoever produced it (a rule, the model, a model-free stage, the
// platform's own resync). Its parameters are the safety_policy section of remedy.yaml; plugins cannot reach around it:
// the loop calls it, not they. check.go is the kernel; the rest of the package (the lab requirements) is not.
package policy

import (
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
	"github.com/MIERAI/remedy-platform/internal/i18n"
)

// Ops: what the policy says about single change ops (<plugin>/<op>), whoever fills them.
type Ops struct {
	// NeedsHuman: per op, the fields only a human may fill; a change of that op must list each in FixSpec.NeedsHuman
	// (they stay empty for the reviewer), else it is not proposed.
	NeedsHuman map[string][]string
	// MitigationOnly: ops that stop the bleeding and are never a root fix.
	MitigationOnly []string
}

// DefaultOps: the op table today (the model's vocabulary, internal/ai, reads the same table).
var DefaultOps = Ops{
	NeedsHuman:     map[string][]string{"api-factory/append-example": {"结果"}},
	MitigationOnly: []string{"gitops/rollback", "gitops/scale-out"},
}

// Gate: the parameters of the checks. A nil Allow / Repeat is off; Ops nil maps = DefaultOps.
type Gate struct {
	Allow  *decide.AllowPolicy
	Repeat *decide.RepeatLimit
	Ops    *Ops
}

// Tried: proposals (opened PRs) of f's action on f's object within window before now — the repeat limit's history.
type Tried func(f contract.FixSpec, window time.Duration) int

// Opened: PRs opened in the incident's namespace within window before now — the storm bound's history.
type Opened func(window time.Duration) int

// Check: the diagnosis as the policy lets it stand, in place: the op table, the allow-list (decide.AllowPolicy.Final),
// the repeat-fix limit and its escalation ladder, then the storm bound (decide.RepeatLimit). A root fix it stops is
// dropped (report only, the reason says why); a mitigation it stops is report only. Returns what the limits stopped,
// for the caller's reason text and trace. A diagnosis that passes is left as it was.
func (g *Gate) Check(d *contract.Diagnosis, tried Tried, opened Opened) []decide.Escalation {
	if d == nil {
		return nil
	}
	// the op table is about the change, not the conclusion: every fix / mitigation present goes through it
	ops := g.Ops
	if ops == nil {
		ops = &DefaultOps
	}
	if f := d.Fix; f != nil && !d.ReportOnly {
		if why := ops.deny(*f, false); why != "" {
			d.Fix, d.Target, d.ReportOnly = nil, nil, true
			d.Reason = join(d.Reason, i18n.T("policy.op-report", why))
		}
	}
	if m := d.Mitigation; m != nil && !m.ReportOnly {
		if why := ops.deny(m.Fix, true); why != "" {
			mm := *m
			mm.ReportOnly, mm.Reason = true, i18n.T("policy.op-report", why)
			d.Mitigation = &mm
		}
	}
	if d.Conclusion == nil { // the allow-list and the repeat limit read the conclusion (as before)
		return nil
	}
	fixWhy, mitWhy := g.Allow.Final(d)
	if fixWhy != "" {
		d.Reason = join(d.Reason, i18n.T("ai.allow-report", fixWhy))
	}
	if mitWhy != "" && d.Mitigation != nil {
		d.Mitigation.Reason = i18n.T("ai.allow-report", mitWhy)
	}
	if g.Repeat == nil || tried == nil {
		return nil
	}
	out := g.Repeat.Apply(d, tried)
	if opened != nil {
		if e := g.Repeat.StormStop(d, opened); e != nil {
			out = append(out, *e)
		}
	}
	return out
}

// deny: why the op table does not let change f be proposed ("" = it does); mitigation: f is a mitigation.
func (o *Ops) deny(f contract.FixSpec, mitigation bool) string {
	op := f.Plugin + "/" + f.Op
	if !mitigation {
		for _, m := range o.MitigationOnly {
			if m == op {
				return op + " is a mitigation, never a root fix"
			}
		}
	}
	var missing []string
	for _, h := range o.NeedsHuman[op] {
		listed := false
		for _, n := range f.NeedsHuman {
			listed = listed || n == h
		}
		if !listed {
			missing = append(missing, h)
		}
	}
	if len(missing) > 0 {
		return op + ": fields only a human may fill are not left to the human (" + strings.Join(missing, ", ") + ")"
	}
	return ""
}

func join(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}
