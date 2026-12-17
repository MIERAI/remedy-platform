// Package recentcommit: the model-free revert of the alerting workload's most recent repository commit
// (action_policy.revert_recent_commit; default off, unverified).
//
// The only model-free revert before it was the image rollback (rule deploy-regression-rollback): a commit that
// changed anything but the image (a pull policy, a scheduling gate, an env value) had no model-free entry, although
// the platform already holds the facts the model leg reverts on. This stage reads only those facts — the recent-change
// and workload-spec labels on the symptom's target:
//
//   - the repository finding (contract.LabelChangeGitops = 1): a commit changed the target and a rollout of it
//     followed, within the lookback before the symptom;
//   - the commit's lead (contract.LabelRepoCommitLead): it was committed at most LeadWindow before the symptom;
//   - the fields it changed (contract.LabelRepoCommitPaths) and the other objects it changed (none: a single-workload
//     change).
//
// The fields must plausibly match the symptom: each symptom family has the places (decide.Where) a change of the
// workload's own manifest can cause it from (families), and the fault-related fields of the commit must lie in the
// fix surfaces of those places. The place is the one whose surface holds most of them. From there the conclusion goes
// through the same axis rules as every other one (axisrules.ResolveFullIn, axisrules.Decide): the origin must be the
// repository's (not drift, not pods changed in place), action_policy.revert_only_cause and the allow-list apply, and
// a place the action policy leaves to a human is report-only. Nothing a benchmark's fault injection alone produces is
// read (no image tag, no commit subject, no task text).
//
// It is the last of the model-free stages: it concludes only when the rules, the differential trees and the
// dependency localization did not.
package recentcommit

import (
	"sort"
	"strconv"
	"time"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
	"github.com/MIERAI/remedy-platform/internal/i18n"
)

// RuleID: the diagnosis's rule id (diagnosis.rule) and the stage's name in pipeline.diagnose.
const (
	RuleID    = "recent-commit-revert"
	StageName = "recent_commit"
)

// LeadWindow: the longest time between the commit and the symptom start (the image rollback rule's 30 minutes).
const LeadWindow = 30 * time.Minute

// notRunning: the places a change of the workload's manifest stops its pods from being placed, pulled, started or
// becoming ready from.
var notRunning = []decide.Where{decide.Image, decide.StartupConfig, decide.Probe, decide.Resources, decide.Scheduling}

// families: symptom kind → the places, in order of preference on a tie, a change of the workload's own manifest can
// cause it from. A workload whose pods do not run also fails its SLOs, so the service-level families include
// notRunning. Kinds without an entry (node, volume filling, data anomalies, custom, ...) are not caused by a
// manifest change in a way the platform can tell: the stage abstains.
var families = map[string][]decide.Where{
	"pod-not-ready":  notRunning,
	"rollout-stuck":  notRunning,
	"crash-loop":     {decide.StartupConfig, decide.RuntimeConfig, decide.Resources, decide.Probe, decide.Image},
	"job-failed":     {decide.StartupConfig, decide.Image, decide.Resources, decide.Scheduling},
	"cpu-throttling": {decide.Resources, decide.Capacity},
	"sli-absent":     append(append([]decide.Where(nil), notRunning...), decide.Observability, decide.Network),
	"target-down":    append(append([]decide.Where(nil), notRunning...), decide.Observability, decide.Network),
}

func init() {
	serving := append(append([]decide.Where(nil), notRunning...), decide.RuntimeConfig, decide.Capacity, decide.Network)
	for _, k := range []string{"availability-burn", "latency-burn", "probe-failure", "freshness-burn", "traffic-drop", "consumer-lag"} {
		families[k] = serving
	}
}

// Stage: the model-free stage. Fixes, Tier and Allow are the ones every other conclusion is decided under.
type Stage struct {
	Vocab decide.Vocab
	Fixes axisrules.Fixes
	Tier  decide.Tier
	Allow *decide.AllowPolicy
	Now   func() time.Time
}

// Conclude: the conclusion (a revert-change, or report-only with the reason) when the facts hold; false = abstain
// with the reason.
func (st Stage) Conclude(s contract.Symptom) (contract.Diagnosis, bool) {
	l := s.Target.Labels
	if s.Target.Kind != "k8s-workload" || s.Target.Name == "" {
		return abstain(i18n.T("rc.abstain-target")), false
	}
	wheres, ok := families[s.Kind]
	if !ok {
		return abstain(i18n.T("rc.abstain-family", s.Kind)), false
	}
	if l[contract.LabelChangeGitops] != "1" {
		return abstain(i18n.T("rc.abstain-no-commit")), false
	}
	lead, err := strconv.Atoi(l[contract.LabelRepoCommitLead])
	if err != nil || lead < 0 || time.Duration(lead)*time.Second > LeadWindow {
		return abstain(i18n.T("rc.abstain-lead", l[contract.LabelRepoCommitLead], int(LeadWindow.Seconds()))), false
	}
	facts := axisrules.FactsOfTarget(s.Target.Name, l).WithFixes(st.Fixes)
	if len(facts.CommitPaths) == 0 || len(facts.CommitOthers) > 0 {
		return abstain(i18n.T("rc.abstain-not-single", l[contract.LabelRepoCommitPaths], l[contract.LabelRepoCommitOthers])), false
	}
	where, ok := st.placeOf(wheres, facts.CommitPaths)
	if !ok {
		return abstain(i18n.T("rc.abstain-fields", l[contract.LabelRepoCommitPaths], s.Kind)), false
	}
	category := categoryOf(where)
	res := axisrules.ResolveFullIn(st.Vocab, category, string(where), "", facts)
	if res.Origin != decide.GitopsChange || res.Source != axisrules.SourceRepo {
		return abstain(i18n.T("rc.abstain-origin", string(res.Origin))), false
	}
	dec := axisrules.Decide(axisrules.Input{Category: category, Axes: res.Axes, Facts: facts, Tier: st.Tier, Allow: st.Allow})
	commit, paths := l[contract.LabelRepoCommit], l[contract.LabelRepoCommitPaths]
	cause := i18n.T("rc.cause", commit, paths, lead, s.Target.Name, string(where))
	reason := i18n.T("rc.reason", s.Target.Name, commit, lead, paths, s.Kind, string(where))
	var fix *contract.FixSpec
	switch {
	case dec.Kind == decide.Revert:
		fix = dec.Fix
		reason += "; " + i18n.T("ai.axis-revert", string(where))
	case dec.Policy != "":
		reason += "; " + i18n.T("ai.allow-report", dec.Policy)
	case facts.OnlyCondition(where):
		reason += "; " + i18n.T("ai.revert-only-condition", string(where))
	case dec.BeyondCause:
		reason += "; " + i18n.T("ai.revert-beyond-cause", string(where))
	default:
		reason += "; " + i18n.T("ai.axis-report", string(where))
	}
	now := time.Now().UTC()
	if st.Now != nil {
		now = st.Now()
	}
	ev := func(n, v string) contract.Claim {
		return contract.Claim{Evidence: contract.Evidence{Name: n, Source: "literal", Query: v, Text: v, At: now}, Rechecked: true, Holds: true}
	}
	claims := []contract.Claim{ev("repo_commit", commit), ev("repo_commit_lead_seconds", strconv.Itoa(lead)),
		ev("repo_commit_paths", paths), ev("change_gitops", "1")}
	return contract.Diagnosis{
		Schema:     contract.SchemaDiagnosis,
		ID:         s.ID + "/rule/" + RuleID,
		Symptom:    s.ID,
		By:         "rule",
		Rule:       RuleID,
		Hypotheses: []contract.Hypothesis{{Statement: cause, Claims: claims, Accepted: true}},
		Conclusion: &contract.Conclusion{Cause: cause, Category: category, Layer: contract.L1Config,
			Where: string(res.Where), Origin: string(res.Origin), OriginSource: res.Source},
		Fix:        fix,
		ReportOnly: fix == nil,
		Reason:     reason,
		At:         now,
	}, true
}

// placeOf: the place of the family whose fix surface holds most of the commit's fault-related fields (the first in the
// family's order on a tie); false when one of those fields is in none of the family's surfaces, or there is none (a
// commit that changed only fields no fault comes from: labels, the rollout strategy, ...).
func (st Stage) placeOf(wheres []decide.Where, paths []string) (decide.Where, bool) {
	var related []string
	for _, p := range paths {
		if p == "…" || p == "(object)" {
			return "", false // not known what changed
		}
		if axisrules.FaultRelated(p) || st.inAny(wheres, p) {
			related = append(related, p)
		}
	}
	if len(related) == 0 {
		return "", false
	}
	for _, p := range related {
		if !st.inAny(wheres, p) {
			return "", false
		}
	}
	best, bestN := decide.Where(""), 0
	for _, w := range wheres {
		surface := axisrules.FixSurfaceIn(st.Fixes, w)
		n := 0
		for _, p := range related {
			if axisrules.PathFits(p, surface) {
				n++
			}
		}
		if n > bestN {
			best, bestN = w, n
		}
	}
	return best, bestN > 0
}

// inAny: the path is in the fix surface of one of the places (under the switches: the scheduling place's full list,
// hostAliases with revert_network_fields).
func (st Stage) inAny(wheres []decide.Where, p string) bool {
	for _, w := range wheres {
		if axisrules.PathFits(p, axisrules.FixSurfaceIn(st.Fixes, w)) {
			return true
		}
	}
	return false
}

// categoryOf: the 1.1 category of the place (its verify default applies), config_regression where there is none.
func categoryOf(w decide.Where) string {
	if c, ok := axisrules.CategoryForWhere(string(w)); ok {
		return c
	}
	switch w {
	case decide.Network:
		return "network_issue"
	case decide.Observability:
		return "observability_gap"
	}
	return "config_regression"
}

// abstain: an abstention carrying only its reason.
func abstain(reason string) contract.Diagnosis { return contract.Diagnosis{Reason: reason} }

// Families: the symptom kinds the stage reads (sorted), for documentation and tests.
func Families() []string {
	out := make([]string, 0, len(families))
	for k := range families {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
