package recentchange

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

// LabelConfigRefsChanged (Provider.ConfigRefs, only when the repository finding is "1"): whether a ConfigMap / Secret
// the workload references was written outside the repository after the repository commit, before the symptom:
// "1" = one was (a write or its creation after the commit), "0" = none was (every reference checked), "?" = not
// confirmed (the references are not known, or a reference has no kube-state-metrics series). decide reads it only for
// fixes_2026_12_14.revert_only_cause: anything but "0" means the commit only set up the condition (report-only).
const LabelConfigRefsChanged = "remedy_change_config_refs"

// labelConfigRefs: workloadspec.LabelConfigRefs (not imported: this package does not depend on the workload spec
// provider; a test checks the two agree).
const labelConfigRefs = "remedy_repo_config_refs"

// repoSuffix: workloadspec.RepoSuffix.
const repoSuffix = ":repo"

// ConfigRefsQueries: the two kube-state-metrics queries for one referenced object (kind ConfigMap or Secret), over the
// window before the evaluation time: created = its creation time (unix seconds); writes = how many writes the window
// saw (resource version changes; a kube-state-metrics that exports the version as a label shows a write as a second
// series) — no result when the object has no series at all. Metadata only: a Secret's data is never read.
func ConfigRefsQueries(namespace, kind, name string, window time.Duration) (created, writes string, ok bool) {
	var metric, label string
	switch kind {
	case "ConfigMap":
		metric, label = "kube_configmap", "configmap"
	case "Secret":
		metric, label = "kube_secret", "secret"
	default:
		return "", "", false
	}
	sel := fmt.Sprintf(`namespace=%q,%s=%q`, namespace, label, name)
	w := strconv.FormatInt(int64(math.Ceil(window.Seconds())), 10) + "s"
	rv := fmt.Sprintf("%s_metadata_resource_version{%s}", metric, sel)
	created = fmt.Sprintf("max(%s_created{%s})", metric, sel)
	writes = fmt.Sprintf("(sum(changes(%s[%s])) or vector(0)) + count(count_over_time(%s[%s])) - 1", rv, w, rv, w)
	return created, writes, true
}

// configRefsFact: LabelConfigRefsChanged and its line for the text. The window of a reference starts at the commit;
// for one the repository declares it starts a sync window later (its applier writes it right after the commit).
func (p *Provider) configRefsFact(ctx context.Context, ns string, labels map[string]string, at time.Time) (fact, line string) {
	refs, known := labels[labelConfigRefs]
	lead, err := strconv.ParseInt(labels[contract.LabelRepoCommitLead], 10, 64)
	switch {
	case !known || refs == "" || err != nil:
		return "?", "  referenced ConfigMaps / Secrets: not known (the workload's references were not read), so whether one was written after the commit is not known.\n"
	case refs == "none":
		return "0", "  referenced ConfigMaps / Secrets: none.\n"
	}
	commitAt := at.Add(-time.Duration(lead) * time.Second)
	var changed, unknown, clean []string
	for _, ref := range strings.Split(refs, "+") {
		declared := strings.HasSuffix(ref, repoSuffix)
		ref = strings.TrimSuffix(ref, repoSuffix)
		kind, name, _ := strings.Cut(ref, "/")
		from := commitAt
		if declared {
			from = from.Add(p.syncWindow())
		}
		window := at.Sub(from)
		qc, qw, ok := ConfigRefsQueries(ns, kind, name, window)
		if !ok || window <= 0 {
			unknown = append(unknown, ref)
			continue
		}
		cr, errC := p.Src.Vector(ctx, qc, at)
		wr, errW := p.Src.Vector(ctx, qw, at)
		created, okC := scalarOf(cr, errC)
		writes, okW := scalarOf(wr, errW)
		switch {
		case okC && created > float64(from.Unix()):
			changed = append(changed, fmt.Sprintf("%s (created %s after the commit)", ref, time.Unix(int64(created), 0).Sub(commitAt).Round(time.Second)))
		case okW && writes > 0:
			changed = append(changed, fmt.Sprintf("%s (written %d time(s) after the commit)", ref, int(writes)))
		case okC && okW:
			clean = append(clean, ref)
		default:
			unknown = append(unknown, ref)
		}
	}
	var b strings.Builder
	b.WriteString("  referenced ConfigMaps / Secrets (kube-state-metrics metadata, between the commit and the symptom):")
	if len(changed) > 0 {
		b.WriteString(" changed: " + strings.Join(changed, ", ") + ";")
	}
	if len(clean) > 0 {
		b.WriteString(" no write seen: " + strings.Join(clean, ", ") + ";")
	}
	if len(unknown) > 0 {
		b.WriteString(" not known (no series): " + strings.Join(unknown, ", ") + ";")
	}
	line = strings.TrimSuffix(b.String(), ";") + "\n"
	switch {
	case len(changed) > 0:
		return "1", line
	case len(unknown) > 0:
		return "?", line
	}
	return "0", line
}

func scalarOf(v []prometheus.Sample, err error) (float64, bool) {
	if err != nil || len(v) == 0 || math.IsNaN(v[0].Value) {
		return 0, false
	}
	return v[0].Value, true
}
