// Package workloadspec: a port.ContextProvider that gives the diagnoser the target workload as its gitops
// repository would deploy it — probes, env, image, resources, replicas (read-only: a checkout of the repo's
// default branch, rendered with kustomize / helm by the gitops plugin's renderer).
//
// It is the desired state, not the running one: an out-of-band change (kubectl set image) shows in Prometheus
// (kube_pod_container_info) but not here — the text says so. The same rendering is what a fix template edits
// (design §6.6), so the model chooses template parameters against the values it will change.
//
// Output: the annotation AnnotationSpec (plain text, no secret values) for the AI diagnoser (document
// workload_spec) and reports; and the liveness / readiness probe facts as target labels (Label*) for rules
// (design §6.13: a liveness path that differs from the readiness path on the same port).
package workloadspec

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/fixer/gitops"
)

// AnnotationSpec: the rendered workload as text.
const AnnotationSpec = "remedy.workload_spec"

// Probe labels (empty when the workload has no liveness httpGet probe).
const (
	LabelProbeContainer     = "remedy_probe_container"      // the container the facts are about
	LabelProbeLivenessPath  = "remedy_probe_liveness_path"  // its liveness httpGet path
	LabelProbeReadinessPath = "remedy_probe_readiness_path" // its readiness httpGet path ("" = none)
	LabelProbePathDiffers   = "remedy_probe_path_differs"   // 1 = liveness path ≠ readiness path on the same port
	// timing for a liveness fix: the current values, or 10s × 3 when the probe kills within 15 s of failing
	LabelProbeFixPeriod    = "remedy_probe_fix_period"
	LabelProbeFixThreshold = "remedy_probe_fix_failure_threshold"
)

// Checkouter: a fresh working copy of a repo's default branch (port.Forge has it).
type Checkouter interface {
	Checkout(ctx context.Context, repo string) (string, error)
}

// Provider: see the package doc.
type Provider struct {
	Forge Checkouter
	// ConfigRefs: also write LabelConfigRefs (on with fixes_2026_12_14.revert_only_cause; off = the labels as before).
	ConfigRefs bool
	// BaselineMarkers: recent_change.baseline_markers (baseline.go); empty = the labels as before.
	BaselineMarkers []string
}

// New returns a provider reading repos through f.
func New(f Checkouter) *Provider { return &Provider{Forge: f} }

// Enrich implements port.ContextProvider. Only k8s workloads with a repo (workload_repos) are looked at; a
// target the gitops layout does not know is noted in the annotation, not an error.
func (p *Provider) Enrich(ctx context.Context, s *contract.Symptom) error {
	t := s.Target
	if t.Kind != "k8s-workload" || t.Repo == "" || t.Namespace == "" || t.Name == "" {
		return nil
	}
	dir, err := p.Forge.Checkout(ctx, t.Repo)
	if err != nil {
		return fmt.Errorf("workload spec: checkout %s: %w", t.Repo, err)
	}
	defer os.RemoveAll(dir)
	text := ""
	r, err := gitops.Render(dir, t.Namespace, t.Name)
	if err == nil {
		labels := make(map[string]string, len(s.Target.Labels)+6)
		for k, v := range s.Target.Labels {
			labels[k] = v
		}
		for k, v := range ProbeFacts(gitops.Workload{Kind: r.Kind, Name: r.Name, Object: r.Object}) {
			labels[k] = v
		}
		if !s.StartsAt.IsZero() {
			for k, v := range RepoFacts(dir, t.Namespace, t.Name, s.StartsAt) {
				labels[k] = v
			}
			if len(p.BaselineMarkers) > 0 {
				if at, ok := BaselineAt(ctx, dir, t.Namespace, p.BaselineMarkers, s.StartsAt); ok {
					applyBaseline(labels, s.StartsAt, at)
				}
			}
		}
		if p.ConfigRefs {
			declared, _ := gitops.RenderAll(dir, t.Namespace, t.Name) // not renderable: nothing is marked as declared
			labels[LabelConfigRefs] = ConfigRefsLabel(ConfigRefs(r.Object), declared)
		}
		s.Target.Labels = labels
	}
	if err != nil {
		text = fmt.Sprintf("The gitops repository has no renderable workload %s/%s: %v\n", t.Namespace, t.Name, err)
	} else {
		text = "Desired state of the target from its gitops repository (default branch, rendered; this is what a fix edits). " +
			"The running pods may differ after an out-of-band change: compare with kube_pod_container_info / kube-state-metrics.\n" + r.SpecText()
	}
	ann := make(map[string]string, len(s.Annotations)+1)
	for k, v := range s.Annotations {
		ann[k] = v
	}
	ann[AnnotationSpec] = text
	s.Annotations = ann
	return nil
}

// RepoFacts: the newest commit at or before the symptom start that changed how the workload renders (contract
// LabelRepoCommit*); "none" when the history shows none; no labels when the history cannot tell (shallow clone,
// a revision that does not render, no git).
func RepoFacts(dir, namespace, name string, startsAt time.Time) map[string]string {
	rc, ok, err := gitops.RecentChange(dir, namespace, name, startsAt)
	switch {
	case err != nil:
		return nil
	case !ok:
		return map[string]string{contract.LabelRepoCommit: "none", contract.LabelRepoCommitLead: "", contract.LabelRepoCommitSubject: "",
			contract.LabelRepoCommitFiles: ""}
	}
	out := map[string]string{
		contract.LabelRepoCommit:        rc.Commit[:12],
		contract.LabelRepoCommitLead:    strconv.FormatInt(int64(startsAt.Sub(rc.At)/time.Second), 10),
		contract.LabelRepoCommitSubject: rc.Subject,
		contract.LabelRepoCommitFiles:   strings.Join(rc.Files, ","),
	}
	if len(rc.Paths) > 0 {
		out[contract.LabelRepoCommitPaths] = truncatePaths(rc.Paths, maxPathsLabel)
		out[contract.LabelRepoCommitOthers] = truncatePaths(rc.Others, maxPathsLabel)
	}
	return out
}

// maxPathsLabel: the length bound of the paths label.
const maxPathsLabel = 300

// truncatePaths: the paths comma-joined, cut at a path boundary within max characters ("…" marks a cut).
func truncatePaths(paths []string, max int) string {
	var b strings.Builder
	for _, p := range paths {
		if b.Len()+len(p)+1 > max {
			b.WriteString(",…")
			break
		}
		if b.Len() > 0 {
			b.WriteString(",")
		}
		b.WriteString(p)
	}
	return b.String()
}

// ProbeFacts: the probe labels of a rendered workload. The container is the first one whose liveness path differs
// from its readiness path (same port), else the first one with a liveness httpGet probe.
func ProbeFacts(w gitops.Workload) map[string]string {
	out := map[string]string{LabelProbeContainer: "", LabelProbeLivenessPath: "", LabelProbeReadinessPath: "",
		LabelProbePathDiffers: "", LabelProbeFixPeriod: "", LabelProbeFixThreshold: ""}
	set := false
	for _, c := range w.Containers() {
		live, _ := gitops.GetAny(c.Spec, "livenessProbe").(map[string]any)
		lp, lport := gitops.Get(live, "httpGet", "path"), gitops.Get(live, "httpGet", "port")
		if live == nil || lp == "" {
			continue
		}
		ready, _ := gitops.GetAny(c.Spec, "readinessProbe").(map[string]any)
		rp, rport := "", ""
		if ready != nil {
			rp, rport = gitops.Get(ready, "httpGet", "path"), gitops.Get(ready, "httpGet", "port")
		}
		differs := rp != "" && rport == lport && rp != lp
		if set && !differs {
			continue
		}
		period, threshold := atoiOr(gitops.Get(live, "periodSeconds"), 10), atoiOr(gitops.Get(live, "failureThreshold"), 3)
		if period*threshold < 15 {
			period, threshold = 10, 3
		}
		out[LabelProbeContainer], out[LabelProbeLivenessPath], out[LabelProbeReadinessPath] = c.Name, lp, rp
		out[LabelProbePathDiffers] = "0"
		if differs {
			out[LabelProbePathDiffers] = "1"
		}
		out[LabelProbeFixPeriod], out[LabelProbeFixThreshold] = strconv.Itoa(period), strconv.Itoa(threshold)
		set = true
		if differs {
			break
		}
	}
	return out
}

func atoiOr(s string, d int) int {
	if n, err := strconv.Atoi(s); err == nil && n > 0 {
		return n
	}
	return d
}
