package workloadspec

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// Baseline commits (recent_change.baseline_markers). A test bed that puts the system back to a known baseline before
// each run (reset the repository, re-apply, restart every workload) leaves a commit and rollouts that are not part of
// any fault, yet look like "a commit changed the workload and a rollout followed it" to the recent-change facts. The
// operator names markers; a commit whose message has a line equal to one of them (after `{namespace}` is replaced by
// the target's namespace, so a repository shared by several environments marks each one apart) declares: the target's
// environment was at its baseline at this commit's time. The newest such commit at or before the symptom start cuts
// the history the platform looks at: a repository commit at or before it is not a recent change (the commit label is
// "none"), and LabelRepoBaselineLead tells the recent-change context to cut its lookback there too (the reset's
// rollouts and restarts). No markers, or no marked commit: nothing changes.

// LabelRepoBaselineLead: seconds from the newest baseline commit to the symptom start (only when there is one).
const LabelRepoBaselineLead = "remedy_repo_baseline_lead"

// baselineScan: how many commits (all paths, newest first) are searched for a baseline marker.
const baselineScan = 200

// BaselineAt: the commit time of the newest commit at or before until whose message has a line equal to one of the
// markers ({namespace} replaced). ok false: none among the last baselineScan commits, no markers, or no git history.
func BaselineAt(ctx context.Context, dir, namespace string, markers []string, until time.Time) (time.Time, bool) {
	want := map[string]bool{}
	for _, m := range markers {
		if m = strings.TrimSpace(strings.ReplaceAll(m, "{namespace}", namespace)); m != "" {
			want[m] = true
		}
	}
	if len(want) == 0 {
		return time.Time{}, false
	}
	cmd := exec.CommandContext(ctx, "git", "-c", "core.hooksPath=/dev/null", "-C", dir, "log", "-n", strconv.Itoa(baselineScan),
		"--format=%ct%x1f%B%x1e")
	out, err := cmd.Output()
	if err != nil {
		return time.Time{}, false
	}
	for _, rec := range strings.Split(string(out), "\x1e") {
		ts, msg, ok := strings.Cut(strings.TrimLeft(rec, "\n"), "\x1f")
		if !ok {
			continue
		}
		sec, err := strconv.ParseInt(strings.TrimSpace(ts), 10, 64)
		if err != nil {
			continue
		}
		at := time.Unix(sec, 0).UTC()
		if at.After(until) {
			continue
		}
		for _, l := range strings.Split(msg, "\n") {
			if want[strings.TrimSpace(l)] {
				return at, true // git log is newest first (commit order; a rebased history with older times is not expected)
			}
		}
	}
	return time.Time{}, false
}

// applyBaseline: the repository labels with the baseline cut: the baseline lead, and a commit at or before it is none.
func applyBaseline(labels map[string]string, startsAt, baseline time.Time) {
	lead := startsAt.Sub(baseline)
	labels[LabelRepoBaselineLead] = strconv.FormatInt(int64(lead/time.Second), 10)
	cutCommit(labels, lead)
}

// BaselineLeadOf: the baseline lead the workload spec context wrote on the target (LabelRepoBaselineLead); ok false
// when there is none (no markers configured, or no marked commit).
func BaselineLeadOf(labels map[string]string) (time.Duration, bool) {
	v, ok := labels[LabelRepoBaselineLead]
	if !ok || v == "" {
		return 0, false
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return time.Duration(n) * time.Second, true
}

// CutAtBaseline: repository labels of another workload of the target's environment (RepoFacts: an upstream, the
// dependency localization's suspect) with the target's baseline cut applied, the same cut the target's own labels
// get: when targetLabels carry a baseline lead, a commit at or before the baseline is none. Without one the labels
// are returned as they are. The environment is reset as a whole, so the target's baseline is its dependencies' too.
func CutAtBaseline(labels, targetLabels map[string]string) map[string]string {
	lead, ok := BaselineLeadOf(targetLabels)
	if !ok || labels == nil {
		return labels
	}
	cutCommit(labels, lead)
	return labels
}

// cutCommit: a repository commit at or before the baseline (lead before the symptom) becomes none.
func cutCommit(labels map[string]string, lead time.Duration) {
	c, ok := labels[contract.LabelRepoCommit]
	if !ok || c == "" || c == "none" {
		return
	}
	cl, err := strconv.ParseInt(labels[contract.LabelRepoCommitLead], 10, 64)
	if err != nil || time.Duration(cl)*time.Second < lead {
		return // after the baseline: a recent change
	}
	labels[contract.LabelRepoCommit], labels[contract.LabelRepoCommitLead] = "none", ""
	labels[contract.LabelRepoCommitSubject], labels[contract.LabelRepoCommitFiles] = "", ""
	delete(labels, contract.LabelRepoCommitPaths)
	delete(labels, contract.LabelRepoCommitOthers)
}
