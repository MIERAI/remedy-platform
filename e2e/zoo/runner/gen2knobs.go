package main

// ZOO_GEN2_FIXES (2026-12-14): the platform switches of fixes_2026_12_14 and the baseline markers, on (all) or a comma
// list of
//
//	origin            fixes_2026_12_14.origin (rollout from the pod template, the full scheduling surface, the
//	                  referenced-configuration check only for places a workload commit can explain)
//	stray_over_drift  fixes_2026_12_14.stray_over_drift (a stray object that names a drifted object wins over the drift)
//	drift_memory      fixes_2026_12_14.drift_memory (a drift restored after the symptom started still counts)
//	baseline          recent_change.baseline_markers: [the runner's marker] + workload_spec: true, and the runner commits
//	                  that marker (an empty commit) at the end of every reset: the reset's own commit and rollouts are
//	                  not a recent repository change
//
// Unset / off = the config as rendered and the reset as before, byte for byte. A part it does not know, or a config the
// section cannot be put into, is an error.

import (
	"context"
	"fmt"
	"regexp"
	"strings"
)

// gen2BaselineMarker: the trailer the runner writes into its baseline commit; {namespace} = the lane's namespace (a
// gitops repository holds several lanes: each one's baseline is its own).
const gen2BaselineMarker = "Remedy-Baseline: {namespace}"

var gen2FixParts = []string{"origin", "stray_over_drift", "drift_memory", "baseline"}

func gen2FixesWanted(v string) (map[string]bool, error) {
	want := map[string]bool{}
	switch v = strings.TrimSpace(v); v {
	case "", "off":
		return want, nil
	case "on":
		for _, p := range gen2FixParts {
			want[p] = true
		}
		return want, nil
	}
	for _, p := range strings.Split(v, ",") {
		p = strings.TrimSpace(p)
		known := false
		for _, k := range gen2FixParts {
			known = known || p == k
		}
		if !known {
			return nil, fmt.Errorf("ZOO_GEN2_FIXES=%q: want on, off or a comma list of %s", v, strings.Join(gen2FixParts, ", "))
		}
		want[p] = true
	}
	return want, nil
}

// gen2FixesOn: the rendered config with the switches ZOO_GEN2_FIXES names. "" / off = as rendered.
func gen2FixesOn(rendered string, getenv func(string) string) (string, error) {
	want, err := gen2FixesWanted(getenv("ZOO_GEN2_FIXES"))
	if err != nil || len(want) == 0 {
		return rendered, err
	}
	s := rendered
	var keys []string
	for _, k := range []string{"origin", "stray_over_drift", "drift_memory"} {
		if want[k] {
			keys = append(keys, k+": true")
		}
	}
	if len(keys) > 0 {
		if regexp.MustCompile(`(?m)^fixes_2026_12_14:`).MatchString(s) {
			return "", fmt.Errorf("ZOO_GEN2_FIXES: the config already has a fixes_2026_12_14: section")
		}
		s = appendTop(s, "fixes_2026_12_14: {"+strings.Join(keys, ", ")+"}")
	}
	if want["baseline"] {
		ws := regexp.MustCompile(`(?m)^workload_spec:.*$`)
		switch m := ws.FindString(s); {
		case m == "":
			s = appendTop(s, "workload_spec: true")
		case !regexp.MustCompile(`^workload_spec:\s*true\b`).MatchString(m):
			s = ws.ReplaceAllString(s, "workload_spec: true")
		}
		rc := regexp.MustCompile(`(?m)^recent_change: \{(.*)\}(.*)$`)
		m := rc.FindStringSubmatch(s)
		if m == nil {
			return "", fmt.Errorf("ZOO_GEN2_FIXES: the config has no one-line `recent_change: {...}` section to put baseline_markers into")
		}
		if strings.Contains(m[1], "baseline_markers") {
			return "", fmt.Errorf("ZOO_GEN2_FIXES: recent_change already sets baseline_markers")
		}
		s = strings.Replace(s, m[0], "recent_change: {"+m[1]+`, baseline_markers: ["`+gen2BaselineMarker+`"]}`+m[2], 1)
	}
	return s, nil
}

// gen2BaselineOn: whether the runner writes its baseline commit (ZOO_GEN2_FIXES names baseline).
func gen2BaselineOn(getenv func(string) string) bool {
	want, err := gen2FixesWanted(getenv("ZOO_GEN2_FIXES"))
	return err == nil && want["baseline"]
}

// baselineMessage: the message of the runner's baseline commit for namespace ns.
func baselineMessage(env, ns string) string {
	return "zoo: " + env + " at baseline\n\n" + strings.ReplaceAll(gen2BaselineMarker, "{namespace}", ns)
}

// commitBaseline: the empty commit that marks this lane's baseline (ZOO_GEN2_FIXES baseline), at the end of a reset.
func (r *runner) commitBaseline(ctx context.Context) error {
	r.gitMu.Lock()
	defer r.gitMu.Unlock()
	_, err := r.git(ctx, "commit", "-q", "--allow-empty", "-m", baselineMessage(r.lane.env, r.ns))
	return err
}
