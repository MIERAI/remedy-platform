package ai

import (
	"strings"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
)

// Template-change facts the kube_state context writes (kubestate.LabelTplChanged*; not imported).
const (
	labelTplChanged          = "remedy_k8s_tpl_changed"
	labelTplChangedContainer = "remedy_k8s_tpl_changed_container"
	labelTplChangedInit      = "remedy_k8s_tpl_changed_init"
	labelInitBlocked         = "remedy_k8s_init_blocked"
	labelSchedRestore        = "remedy_k8s_sched_restore"
	labelSchedRestoreFields  = "remedy_k8s_sched_restore_fields"
)

// ReconcileObjectFix (design §6.8): when the workload's newest release changed exactly what the conclusion blames, the
// fix undoes that change instead of tuning around it — rule and AI diagnoses alike; true = changed.
//
//   - probe_misconfiguration with a set-probe fix, and the release changed a probe → restore-probe (the last different
//     revision from git history) for the same probe;
//   - crash_loop_bad_config and the release changed command / args / env → restore-config (platform op: the container's
//     configuration from the last different revision); an existing model fix is replaced.
//   - scheduling_failure and the release changed the scheduling constraint the scheduler's reasons point at (kube_state
//     sched_restore = 1: never for node-side reasons) → restore-scheduling (platform op).
//
// Without such a release (or for other categories) nothing changes.
func ReconcileObjectFix(d *contract.Diagnosis, s contract.Symptom) bool {
	c := d.Conclusion
	l := s.Target.Labels
	changed := strings.Split(l[labelTplChanged], "+")
	has := func(fs ...string) bool {
		for _, x := range changed {
			for _, f := range fs {
				if x == f {
					return true
				}
			}
		}
		return false
	}
	if c == nil || l[labelTplChanged] == "" || l[labelTplChanged] == "none" {
		return false
	}
	if c.Category == "scheduling_failure" && l[labelSchedRestore] == "1" {
		d.Fix = &contract.FixSpec{Plugin: "gitops", Op: "restore-scheduling", Fields: map[string]any{}}
		d.Reason = joinReason(d.Reason, i18n.T("ai.objfix-sched", l[labelSchedRestoreFields]))
		return true
	}
	container := l[labelTplChangedContainer]
	initBlocked := l[labelInitBlocked] != "" && l[labelInitBlocked] != "0"
	switch {
	// the release changed an init container and the pods are stuck in Init (crash / error): restore that init container
	case c.Category == "crash_loop_bad_config" && l[labelTplChangedInit] == "1" && initBlocked &&
		has("init_image", "init_command", "init_args", "init_env"):
		d.Fix = &contract.FixSpec{Plugin: "gitops", Op: "restore-config", Fields: map[string]any{"container": container, "init": true}}
		d.Reason = joinReason(d.Reason, i18n.T("ai.objfix-init", container, l[labelTplChanged]))
		return true
	case c.Category == "probe_misconfiguration" && has("probe") && d.Fix != nil && d.Fix.Op == "set-probe":
		probe, _ := d.Fix.Fields["probe"].(string)
		params := map[string]any{"probe": probe}
		if cn, _ := d.Fix.Fields["container"].(string); cn != "" {
			params["container"] = cn
		} else if container != "" {
			params["container"] = container
		}
		f, err := BuildFix("probe_misconfiguration", "restore-probe", params)
		if err != nil {
			return false
		}
		d.Fix = f
		d.Reason = joinReason(d.Reason, i18n.T("ai.objfix-probe", probe))
		return true
	case c.Category == "crash_loop_bad_config" && (has("command", "args", "env") || has("volumes")) && l[labelTplChangedInit] != "1":
		fields := map[string]any{}
		if container != "" {
			fields["container"] = container
		}
		d.Fix = &contract.FixSpec{Plugin: "gitops", Op: "restore-config", Fields: fields}
		d.Reason = joinReason(d.Reason, i18n.T("ai.objfix-config", l[labelTplChanged]))
		return true
	}
	return false
}
