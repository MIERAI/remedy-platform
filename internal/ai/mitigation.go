package ai

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// RollbackWindow: a rollback is a sensible mitigation only when the symptom started this soon after
// the target's image changed (the recent-change context's lead). Rules use the same window.
const RollbackWindow = 30 * time.Minute

// CheckMitigation validates a model-proposed mitigation (allowlist, layer) and checks it against
// platform facts — never against the model's own claims: a rollback needs the recent-change context
// to say the target's image changed shortly before the symptom started, and the versions it names come
// from that context (fields from / to), not from the model.
func CheckMitigation(f contract.FixSpec, layer contract.Layer, s contract.Symptom) (*contract.Mitigation, error) {
	fix, err := ValidateMitigation(f, layer)
	if err != nil {
		return nil, err
	}
	m := &contract.Mitigation{Fix: *fix}
	if fix.Op != "rollback" {
		return m, nil
	}
	c, err := RecentImageChange(s)
	if err != nil {
		return nil, err
	}
	if want, _ := fix.Fields["container"].(string); want != "" && want != c.Container {
		return nil, fmt.Errorf("rollback of container %s, but the image that changed is container %s's", want, c.Container)
	}
	fix.Fields["container"] = c.Container
	fix.Fields["from"], fix.Fields["to"] = c.TagTo, c.TagFrom
	m.Fix, m.Why = *fix, c.Why()
	return m, nil
}

// ImageChange: the recent image change of a symptom's target, from its recent-change labels.
type ImageChange struct {
	Container      string
	ImageFrom      string
	ImageTo        string
	TagFrom, TagTo string
	Lead           time.Duration // symptom start − change
	StartsAt       time.Time
}

// Why: the reason to roll back, in Chinese, from platform facts only.
func (c ImageChange) Why() string {
	return fmt.Sprintf("症状在容器 %s 的镜像从 %s 换成 %s 之后 %s 开始(平台从 Prometheus 查到的上线记录); 先回滚到上一个版本止血, 再查根因",
		c.Container, c.ImageFrom, c.ImageTo, c.Lead.Round(time.Second))
}

// RecentImageChange reads the recent-change labels of a symptom's target (set by the recentchange
// context provider) and returns the change when it is an image change within RollbackWindow before
// the symptom started.
func RecentImageChange(s contract.Symptom) (ImageChange, error) {
	l := s.Target.Labels
	if l[contract.LabelChange] != "image" {
		what := l[contract.LabelChange]
		if what == "" {
			what = "没有最近变更的上下文"
		}
		return ImageChange{}, fmt.Errorf("rollback needs a recent image change of the target (recent_change: %s)", what)
	}
	lead, err := strconv.ParseFloat(l[contract.LabelChangeLead], 64)
	if err != nil {
		return ImageChange{}, fmt.Errorf("recent change without lead time: %v", err)
	}
	c := ImageChange{
		Container: l[contract.LabelChangeContainer], ImageFrom: l[contract.LabelChangeImageFrom], ImageTo: l[contract.LabelChangeImageTo],
		TagFrom: l[contract.LabelChangeTagFrom], TagTo: l[contract.LabelChangeTagTo],
		Lead: time.Duration(lead * float64(time.Second)), StartsAt: s.StartsAt,
	}
	switch {
	case c.Lead < 0 || c.Lead > RollbackWindow:
		return ImageChange{}, fmt.Errorf("the image changed %s before the symptom started; a rollback needs 0..%s", c.Lead, RollbackWindow)
	case c.Container == "" || c.TagFrom == "" || c.TagTo == "" || c.TagFrom == c.TagTo:
		return ImageChange{}, fmt.Errorf("the recent change does not name the container and two different versions")
	}
	return c, nil
}

// GateMitigation applies the mitigation accuracy gate (keyed by plugin/op) to an AI diagnosis's
// mitigation. Gates without AllowMitigation, errors and refusals make it report-only.
func GateMitigation(ctx context.Context, g Gate, d *contract.Diagnosis) {
	m := d.Mitigation
	if m == nil || m.ReportOnly {
		return
	}
	mg, ok := g.(MitigationGate)
	if g == nil || !ok {
		m.ReportOnly, m.Reason = true, "没有止血修法的准确率闸门: 只出报告"
		return
	}
	op := m.Fix.Plugin + "/" + m.Fix.Op
	var allow bool
	var why string
	var err error
	if mmg, ok := g.(ModelMitigationGate); ok && d.Model != "" {
		allow, why, err = mmg.AllowMitigationModel(ctx, op, d.By, d.Model)
	} else {
		allow, why, err = mg.AllowMitigation(ctx, op, d.By)
	}
	switch {
	case err != nil:
		m.ReportOnly, m.Reason = true, "止血闸门出错, 只出报告: "+err.Error()
	case !allow:
		m.ReportOnly, m.Reason = true, why
	default:
		m.Reason = strings.TrimSpace(why)
	}
}
