package propose

import (
	"fmt"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/rule"
)

// PR scope (NEXT.md 15): a PR is opened only where the platform can both land the fix and confirm it
// afterwards. Code-level conclusions (L3 / L4, or an issue as the fix) never become PRs, and neither
// does a proposal without a verify spec: after the merge nobody could tell whether it worked, and the
// incident would sit in `merged` forever.

// NoVerifyNote: the report-only reason of a proposal without a verify spec.
const NoVerifyNote = "没有确认条件, 合并后无法判断是否修好, 只出报告"

// CodeLevel: the proposal is a code-level problem (L3 / L4, or its fix is an issue for a human).
func CodeLevel(p contract.Proposal) bool {
	return p.Layer == contract.L3Code || p.Layer == contract.L4Factory || p.Change.Plugin == "issue"
}

// DefaultVerify fills in the per-category default verify spec (user config verify.defaults) when the
// diagnosis brought none — AI diagnoses never do, and the platform does not invent queries. The
// template is expanded for the symptom like a rule's verify ($api, $namespace, $name, $label_x, ...);
// the memory_leak mitigation default applies on top. A diagnosis's own verify always wins.
func DefaultVerify(p *contract.Proposal, s contract.Symptom, defaults map[string]contract.VerifySpec) error {
	if p.Verify != nil {
		return nil
	}
	tmpl, ok := defaults[p.Category]
	if !ok {
		return nil
	}
	v, err := rule.NewVars(s).RenderVerify(tmpl)
	if err != nil {
		return err
	}
	p.Verify = verifySpec(p.Category, p.Change, &v)
	return nil
}

// scope: whether the proposal may become a PR, and (when not) whether to keep it on the incident as
// the description of what would have been proposed, plus the Chinese reason.
func (p *Proposer) scope(prop *contract.Proposal, s contract.Symptom) (ok, keep bool, why string) {
	if CodeLevel(*prop) {
		why = fmt.Sprintf("修复层 %s(%s): 代码层的问题不开 PR, 只出报告", prop.Layer, prop.Category)
		if p.NoIssues {
			return false, false, why + "(propose.issues: false)"
		}
		if prop.Change.Plugin == "issue" {
			if t, _ := prop.Change.Fields["title"].(string); t != "" {
				why += "; 建议由人开 issue:「" + t + "」"
			}
		}
		return false, true, why
	}
	if err := DefaultVerify(prop, s, p.VerifyDefaults); err != nil {
		return false, true, fmt.Sprintf("类别 %s 的默认确认条件无法展开(%v), %s", prop.Category, err, NoVerifyNote)
	}
	if prop.Verify == nil {
		return false, true, fmt.Sprintf("%s(类别 %s 没有 verify; 使用方配置 verify.defaults 里可以给这个类别配默认确认条件)", NoVerifyNote, prop.Category)
	}
	return true, true, ""
}
