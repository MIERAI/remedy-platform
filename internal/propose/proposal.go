// Package propose: diagnosis → proposal → PR (design §6.1, §6.2).
//
// One proposal = one PR on branch remedy/<id>. The policies — eligibility, dedupe, rejection memory,
// rate limit — are separate functions so each can be tested on its own; Proposer chains them and
// Opener does the actual checkout → fixer → PR, leaving nothing half-done on failure.
package propose

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/fixer/live"
	"github.com/MIERAI/remedy-platform/internal/i18n"
)

// ProposalField: the FixSpec.Fields key through which the proposal id reaches fixer plugins (they
// write it into `# remedy: <id>` comments). PluginRequest has no field for it yet.
const ProposalField = "remedy_proposal"

// TrackField: the FixSpec.Fields key telling a fixer plugin that the change is a mitigation (the gitops
// plugin then refuses a set-resources that lowers the memory limit).
const TrackField = "remedy_track"

// SurfaceField: the FixSpec.Fields key carrying the fix surface (field names) to a revert-change when the partial revert
// is on (gitops.SurfaceField). Added by the Opener only, so it is not part of a proposal's identity.
const SurfaceField = "remedy_fix_surface"

// ErrNoProposal: the diagnosis does not lead to a PR (report-only, L0, no conclusion, no fix).
var ErrNoProposal = errors.New("no proposal")

// Eligible: whether a diagnosis may produce a PR at all, and why not.
func Eligible(d contract.Diagnosis) (bool, string) {
	switch {
	case d.ReportOnly:
		r := i18n.T("elig.report-only")
		if d.Reason != "" {
			r += ": " + d.Reason
		}
		return false, r
	case d.Conclusion == nil:
		r := i18n.T("elig.no-conclusion")
		if d.Reason != "" {
			r += ": " + d.Reason
		}
		return false, r
	case d.Conclusion.Layer == contract.L0NoFix && (d.Fix == nil || d.Fix.Plugin != live.Plugin): // a live op acts whatever the layer (§6.40)
		return false, i18n.T("elig.l0") + d.Conclusion.Cause
	case d.Fix == nil:
		return false, i18n.T("elig.no-fix")
	case d.Fix.Plugin == "" || d.Fix.Op == "":
		return false, i18n.T("elig.no-op")
	}
	return true, ""
}

// TargetName: the target part of a proposal id.
func TargetName(t contract.Target) string {
	for _, s := range []string{t.API, t.Name, t.Kind} {
		if s != "" {
			return s
		}
	}
	return "unknown"
}

// ChangeHash: 8 hex chars of the canonical change (plugin, op, file, path, value, fields; JSON with
// sorted keys). Evidence and time are not part of it: the same change always has the same hash.
func ChangeHash(c contract.FixSpec) string {
	fields := map[string]any{}
	for k, v := range c.Fields {
		if k != ProposalField && k != TrackField {
			fields[k] = v
		}
	}
	canon := struct {
		Plugin string         `json:"plugin"`
		Op     string         `json:"op"`
		File   string         `json:"file"`
		Path   string         `json:"path"`
		Value  any            `json:"value"`
		Fields map[string]any `json:"fields"`
	}{c.Plugin, c.Op, c.File, c.Path, c.Value, fields}
	b, err := json.Marshal(canon)
	if err != nil { // unmarshalable value: fall back to its printed form (still deterministic)
		b = []byte(fmt.Sprintf("%#v", canon))
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])[:8]
}

// ProposalID: <category>/<api or target name>/<change hash>.
func ProposalID(category string, t contract.Target, c contract.FixSpec) string {
	return category + "/" + TargetName(t) + "/" + ChangeHash(c)
}

// Fieldless: the change carries nothing that says what it acts on (revert-change, restart: no path, no value, no
// fields). Its change hash is then the same for every proposal of that op, so two proposals for one target would share
// an id and a branch name; Build adds the commit it acts on, Handle numbers the rounds.
func Fieldless(c contract.FixSpec) bool {
	if c.Path != "" || c.Value != nil {
		return false
	}
	for k := range c.Fields {
		if k != ProposalField && k != TrackField {
			return false
		}
	}
	return true
}

// commitToken: the short hash of the repository commit the symptom's facts name (contract.LabelRepoCommit), or ""
// (no repository fact, "none", something that is not a hash).
func commitToken(s contract.Symptom) string {
	c := s.Target.Labels[contract.LabelRepoCommit]
	if c == "" {
		c = s.Labels[contract.LabelRepoCommit]
	}
	if len(c) < 7 {
		return ""
	}
	for _, r := range c {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return ""
		}
	}
	return c[:7]
}

// roundSuffix: "-r<n>" at the end of an id (n >= 2): Handle's number of the round of a fieldless change.
var roundSuffix = regexp.MustCompile(`-r\d+$`)

// BaseID: id without its round suffix. Only the last segment (the hash part) is looked at, a target named "x-r2"
// stays as it is.
func BaseID(id string) string {
	i := strings.LastIndex(id, "/")
	return id[:i+1] + roundSuffix.ReplaceAllString(id[i+1:], "")
}

// SameProposal: a and b are the same proposal, whatever round each of them was numbered in.
func SameProposal(a, b string) bool { return BaseID(a) == BaseID(b) }

func roundID(base string, n int) string {
	if n <= 1 {
		return base
	}
	return fmt.Sprintf("%s-r%d", base, n)
}

// Branch: remedy/<id with slashes replaced by '-'>.
func Branch(id string) string {
	return "remedy/" + strings.ReplaceAll(id, "/", "-")
}

// CollectEvidence: the evidence of the accepted hypotheses (all hypotheses when none is marked
// accepted), deduplicated by name + query, in order.
func CollectEvidence(d contract.Diagnosis) []contract.Evidence {
	accepted := false
	for _, h := range d.Hypotheses {
		accepted = accepted || h.Accepted
	}
	seen := map[string]bool{}
	var out []contract.Evidence
	for _, h := range d.Hypotheses {
		if accepted && !h.Accepted {
			continue
		}
		for _, c := range h.Claims {
			if !c.Holds && strings.HasPrefix(c.Note, contract.UnverifiedNote) {
				continue // an unverified claim (could not be evaluated) is not evidence
			}
			k := c.Evidence.Name + "\x00" + c.Evidence.Query
			if seen[k] {
				continue
			}
			seen[k] = true
			out = append(out, c.Evidence)
		}
	}
	return out
}

// ChangedTarget: the object a change edits — proposal.target. Usually the symptom's target (the workload the fixer
// resolves); a change that names another object (resync: fields kind / name, e.g. the Service that drifted while the
// symptom is on its caller; revert-change: an upstream workload whose commit is reverted, action_policy.revert_upstream)
// targets that object, in the symptom's namespace and repository. A revert-change is redirected only to a workload
// (Deployment / StatefulSet / DaemonSet); otherwise the target stays the symptom's and the gitops plugin refuses the
// fields that do not name it.
func ChangedTarget(s contract.Symptom, c contract.FixSpec) contract.Target {
	kind, _ := c.Fields["kind"].(string)
	name, _ := c.Fields["name"].(string)
	if name == "" || name == s.Target.Name {
		return s.Target
	}
	switch {
	case c.Op == "resync":
	case c.Op == "revert-change" && axisrules.UpstreamKind(kind):
	default:
		return s.Target
	}
	switch kind {
	case "Deployment", "StatefulSet", "DaemonSet":
		kind = "k8s-workload"
	}
	return contract.Target{Kind: kind, Name: name, Namespace: s.Target.Namespace, Repo: s.Target.Repo}
}

// Build turns a diagnosis into a proposal. ErrNoProposal (wrapped with the reason) when ineligible.
func Build(incident string, s contract.Symptom, d contract.Diagnosis, previous []string, now time.Time) (contract.Proposal, error) {
	if ok, why := Eligible(d); !ok {
		return contract.Proposal{}, fmt.Errorf("%w: %s", ErrNoProposal, why)
	}
	c := d.Conclusion
	change := *d.Fix
	id := ProposalID(c.Category, ChangedTarget(s, change), change)
	if tok := commitToken(s); tok != "" && Fieldless(change) {
		id += "-" + tok // the change names no object of its own; the commit it acts on tells proposals apart
	}
	return contract.Proposal{
		Schema:        contract.SchemaProposal,
		ID:            id,
		Incident:      incident,
		Diagnosis:     contract.DiagnosisRef{By: d.By, Rule: d.Rule, Entry: d.Entry, Model: d.Model, Confidence: c.Confidence},
		Category:      c.Category,
		Where:         c.Where,
		Layer:         c.Layer,
		Cause:         c.Cause,
		Target:        ChangedTarget(s, change),
		Evidence:      CollectEvidence(d),
		Change:        change,
		ExcludedFixes: d.Excludes,
		NeedsHuman:    change.NeedsHuman,
		Verify:        verifySpec(c.Category, change, d.Verify),
		PreviousFixes: previous,
		At:            now.UTC(),
	}, nil
}

// CategoryMemoryLeak: the diagnosis category of a leak (internal/ai vocabulary, rules use the same id).
const CategoryMemoryLeak = "memory_leak"

// verifySpec: the diagnosis's verify spec, with one platform default: raising a memory limit for a
// diagnosed leak only buys time, so its verification is a mitigation (design §6.3): its best outcome is
// mitigated, and the incident is re-diagnosed for the cause. Only for memory_leak: for a limit that is
// simply too small (resource_limit_misconfiguration) the same change is the real fix. A nil spec stays
// nil (there is no generic default query; see NEXT.md).
func verifySpec(category string, change contract.FixSpec, v *contract.VerifySpec) *contract.VerifySpec {
	if v == nil || v.Mitigation || category != CategoryMemoryLeak {
		return v
	}
	if change.Plugin != "gitops" || change.Op != "set-resources" || change.Fields["limits.memory"] == nil {
		return v
	}
	cp := *v
	cp.Mitigation = true
	return &cp
}
