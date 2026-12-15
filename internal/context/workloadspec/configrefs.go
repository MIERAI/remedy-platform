package workloadspec

import (
	"sort"
	"strings"
)

// LabelConfigRefs: the ConfigMaps and Secrets the rendered workload's pod template references (env valueFrom, envFrom,
// volumes, projected volume sources), "+"-joined as <Kind>/<name>, a name the repository itself declares marked with
// the suffix ":repo"; "none" when it references none. Written only by a provider with ConfigRefs on
// (fixes_2026_12_14.revert_only_cause): the recent-change context reads it to check whether one of them was changed outside the
// repository after the repository commit (recentchange.ConfigRefsQueries). Names only, never a value.
const LabelConfigRefs = "remedy_repo_config_refs"

// RepoSuffix marks a reference the repository declares (its applier writes it: a write right after the commit is the
// sync, not a hand edit).
const RepoSuffix = ":repo"

// ConfigRefs: the ConfigMaps / Secrets a rendered workload's pod template references ("ConfigMap/<name>",
// "Secret/<name>"), sorted, without duplicates. Optional references count too: whether the object exists is the
// recent-change check's business.
func ConfigRefs(obj map[string]any) []string {
	spec := podTemplateSpec(obj)
	if spec == nil {
		return nil
	}
	set := map[string]bool{}
	add := func(kind string, m map[string]any) {
		if n, _ := m["name"].(string); n != "" {
			set[kind+"/"+n] = true
		}
	}
	for _, key := range []string{"containers", "initContainers", "ephemeralContainers"} {
		for _, c := range list(spec[key]) {
			for _, e := range list(c["env"]) {
				vf, _ := e["valueFrom"].(map[string]any)
				if r, ok := vf["configMapKeyRef"].(map[string]any); ok {
					add("ConfigMap", r)
				}
				if r, ok := vf["secretKeyRef"].(map[string]any); ok {
					add("Secret", r)
				}
			}
			for _, e := range list(c["envFrom"]) {
				if r, ok := e["configMapRef"].(map[string]any); ok {
					add("ConfigMap", r)
				}
				if r, ok := e["secretRef"].(map[string]any); ok {
					add("Secret", r)
				}
			}
		}
	}
	for _, v := range list(spec["volumes"]) {
		if r, ok := v["configMap"].(map[string]any); ok {
			add("ConfigMap", r)
		}
		if r, ok := v["secret"].(map[string]any); ok {
			if n, _ := r["secretName"].(string); n != "" {
				set["Secret/"+n] = true
			}
		}
		if p, ok := v["projected"].(map[string]any); ok {
			for _, s := range list(p["sources"]) {
				if r, ok := s["configMap"].(map[string]any); ok {
					add("ConfigMap", r)
				}
				if r, ok := s["secret"].(map[string]any); ok {
					add("Secret", r)
				}
			}
		}
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ConfigRefsLabel: the LabelConfigRefs value for refs, marking those declared among the rendered objects of the
// workload's environment (declared: nil when they could not be rendered: nothing is marked).
func ConfigRefsLabel(refs []string, declared []map[string]any) string {
	if len(refs) == 0 {
		return "none"
	}
	have := map[string]bool{}
	for _, o := range declared {
		kind, _ := o["kind"].(string)
		md, _ := o["metadata"].(map[string]any)
		name, _ := md["name"].(string)
		if kind != "" && name != "" {
			have[kind+"/"+name] = true
		}
	}
	out := make([]string, len(refs))
	for i, r := range refs {
		out[i] = r
		if have[r] {
			out[i] += RepoSuffix
		}
	}
	return strings.Join(out, "+")
}

// podTemplateSpec: spec.template.spec of a workload (spec.jobTemplate.spec.template.spec of a CronJob); nil when
// there is none.
func podTemplateSpec(obj map[string]any) map[string]any {
	spec, _ := obj["spec"].(map[string]any)
	if jt, ok := spec["jobTemplate"].(map[string]any); ok {
		spec, _ = jt["spec"].(map[string]any)
	}
	tpl, _ := spec["template"].(map[string]any)
	ps, _ := tpl["spec"].(map[string]any)
	return ps
}

func list(v any) []map[string]any {
	xs, _ := v.([]any)
	out := make([]map[string]any, 0, len(xs))
	for _, x := range xs {
		if m, ok := x.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}
