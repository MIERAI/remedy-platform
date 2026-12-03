package regress

import (
	"fmt"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// Verified: the label an incident earns by itself, without a person — its root fix was merged and the effect
// check confirmed it (outcome resolved after a merged PR), with no mitigation before it (a symptom gone after a
// mitigation says little about the root fix). Otherwise nil and why not.
func Verified(inc port.Incident, now time.Time) (*Expect, *Label, string) {
	o := inc.Outcome
	switch {
	case o == nil:
		return nil, nil, "没有结果"
	case o.State != contract.OutcomeResolved:
		return nil, nil, "结果是 " + o.State + ", 不是确认修好"
	case inc.PR == nil || inc.PR.MergedAt == nil:
		return nil, nil, "没有合并的 PR(症状自己消失的不算确认)"
	case o.Track == contract.TrackMitigation:
		return nil, nil, "止血不是根因的确认"
	case o.Category == "" || o.Op == "":
		return nil, nil, "结果缺少类别或修法"
	case !BeyondSymptom(o.Verified):
		// design §6.10: a wrong fix that cleared a secondary alert passes a symptom-only check (zoo 12-03: a CPU fix
		// cleared CPUThrottlingHigh while the memory crash loop went on) — never an answer
		return nil, nil, "确认只看了症状(没有原因信号, 也没有 workload 健康检查), 不能当标准答案"
	}
	for _, t := range inc.Tried {
		if t.Track == contract.TrackMitigation {
			return nil, nil, "修好之前做过止血, 确认可能来自止血"
		}
	}
	e := &Expect{Category: o.Category, Workload: inc.Symptom.Target.Name, Fix: o.Op, Outcome: "resolved",
		Note: fmt.Sprintf("平台的修法 %s 合并后确认修好(%s)", o.Op, o.PR)}
	return e, &Label{Status: StatusLabeled, Source: SourceVerified, By: "remedy verify", At: now.UTC(), Checks: o.Verified}, ""
}

// BeyondSymptom: the verification held more than the symptom (a cause signal or the workload health check).
func BeyondSymptom(checks []string) bool {
	for _, c := range checks {
		if c == contract.VerifiedCause || c == contract.VerifiedHealth {
			return true
		}
	}
	return false
}

// FromHuman: the expectation a human label in the ledger gives (ok = false: no usable label). correct → the
// outcome's category (and its op when that op resolved it, "no fix" when it ended L0); incorrect with an actual
// category → that category, fix and outcome unknown.
func FromHuman(o contract.Outcome, workload string, now time.Time) (*Expect, *Label, bool) {
	e := &Expect{Workload: workload}
	switch o.Human {
	case "correct":
		if o.Category == "" {
			return nil, nil, false
		}
		e.Category = o.Category
		switch o.State {
		case contract.OutcomeResolved:
			if o.Op != "" && o.PR != "" {
				e.Fix, e.Outcome = o.Op, "resolved"
			}
		case contract.OutcomeNoFix:
			e.Fix, e.Outcome = "none", "no-fix"
		}
	case "incorrect":
		if o.Actual == "" || o.Actual == "no-fault" {
			return nil, nil, false
		}
		e.Category = o.Actual
	default:
		return nil, nil, false
	}
	e.Note = o.HumanNote
	return e, &Label{Status: StatusLabeled, Source: SourceHuman, By: "ledger", At: now.UTC(), Note: "经验库里的人工标注 " + o.Human}, true
}

// Pending: the label of a fixture nobody has confirmed.
func Pending(why string, now time.Time) *Label {
	return &Label{Status: StatusPending, At: now.UTC(), Note: "没有可信的标准答案(" + why + "): 不计分, 等人标注(remedy regress label)"}
}

// LiveOf: what the instance concluded (comparison only).
func LiveOf(inc port.Incident) *Live {
	l := &Live{State: inc.State}
	if d := inc.Diagnosis; d != nil {
		l.By = d.By
		if d.Conclusion != nil {
			l.Category, l.Layer = d.Conclusion.Category, string(d.Conclusion.Layer)
		}
		if d.Fix != nil {
			l.Fix = d.Fix.Plugin + "/" + d.Fix.Op
		}
		if d.Mitigation != nil {
			l.Mitigation = d.Mitigation.Fix.Plugin + "/" + d.Mitigation.Fix.Op
		}
		l.Reason = Truncate(d.Reason, 300)
	}
	if inc.Proposal != nil && l.Fix == "" && inc.Proposal.Track != contract.TrackMitigation {
		l.Fix = inc.Proposal.Change.Plugin + "/" + inc.Proposal.Change.Op
	}
	if inc.Outcome != nil && l.Reason == "" {
		l.Reason = Truncate(inc.Outcome.Note, 300)
	}
	return l
}
