package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"time"
)

// Stale configuration: a pod reads a Secret / ConfigMap through env (valueFrom, envFrom) once, at start. A scenario
// that changes one outside git (secret-password-corrupted: `kubectl patch secret`, then a rollout restart) leaves pods
// running with the bad value after the reset has applied the good one back — they do not restart by themselves, are
// Ready (a lazy DB pool), have no restarts, so nothing else in the reset replaces them. Seen 2026-12-03: every later
// scenario in that lane was invalid ("baseline not quiet": order intake 503, freshness absent) until the end of the
// night. The rule here: a pod that started before the last change of a Secret / ConfigMap it uses is stale.
//
// "Last change" = the newest managedFields[].time of the object (every write — apply, patch, replace — records one;
// a no-op apply does not). Volumes are included: mounted ConfigMaps / Secrets update in place, but subPath mounts and
// programs that read them once do not.

type k8sMeta struct {
	Name            string    `json:"name"`
	CreationTime    time.Time `json:"creationTimestamp"`
	OwnerReferences []struct {
		Kind string `json:"kind"`
	} `json:"ownerReferences"`
	ManagedFields []struct {
		Time *time.Time `json:"time"`
	} `json:"managedFields"`
}

// changedAt: the last write to the object (creation when it has no managedFields).
func (m k8sMeta) changedAt() time.Time {
	t := m.CreationTime
	for _, f := range m.ManagedFields {
		if f.Time != nil && f.Time.After(t) {
			t = *f.Time
		}
	}
	return t
}

type envSource struct {
	ValueFrom *struct {
		SecretKeyRef    *struct{ Name string } `json:"secretKeyRef"`
		ConfigMapKeyRef *struct{ Name string } `json:"configMapKeyRef"`
	} `json:"valueFrom"`
}

type envFromSource struct {
	SecretRef    *struct{ Name string } `json:"secretRef"`
	ConfigMapRef *struct{ Name string } `json:"configMapRef"`
}

type podContainer struct {
	Env     []envSource     `json:"env"`
	EnvFrom []envFromSource `json:"envFrom"`
}

type podJSON struct {
	Metadata k8sMeta `json:"metadata"`
	Spec     struct {
		Containers     []podContainer `json:"containers"`
		InitContainers []podContainer `json:"initContainers"`
		Volumes        []struct {
			Secret    *struct{ SecretName string } `json:"secret"`
			ConfigMap *struct{ Name string }       `json:"configMap"`
			Projected *struct {
				Sources []struct {
					Secret    *struct{ Name string } `json:"secret"`
					ConfigMap *struct{ Name string } `json:"configMap"`
				} `json:"sources"`
			} `json:"projected"`
		} `json:"volumes"`
	} `json:"spec"`
	Status struct {
		Phase     string     `json:"phase"`
		StartTime *time.Time `json:"startTime"`
	} `json:"status"`
}

type objList[T any] struct {
	Items []T `json:"items"`
}

// refs: "secret/<name>" / "configmap/<name>" the pod reads.
func (p podJSON) refs() []string {
	set := map[string]bool{}
	add := func(kind, name string) {
		if name != "" {
			set[kind+"/"+name] = true
		}
	}
	for _, c := range append(append([]podContainer(nil), p.Spec.InitContainers...), p.Spec.Containers...) {
		for _, e := range c.Env {
			if vf := e.ValueFrom; vf != nil {
				if vf.SecretKeyRef != nil {
					add("secret", vf.SecretKeyRef.Name)
				}
				if vf.ConfigMapKeyRef != nil {
					add("configmap", vf.ConfigMapKeyRef.Name)
				}
			}
		}
		for _, e := range c.EnvFrom {
			if e.SecretRef != nil {
				add("secret", e.SecretRef.Name)
			}
			if e.ConfigMapRef != nil {
				add("configmap", e.ConfigMapRef.Name)
			}
		}
	}
	for _, v := range p.Spec.Volumes {
		if v.Secret != nil {
			add("secret", v.Secret.SecretName)
		}
		if v.ConfigMap != nil {
			add("configmap", v.ConfigMap.Name)
		}
		if v.Projected != nil {
			for _, s := range v.Projected.Sources {
				if s.Secret != nil {
					add("secret", s.Secret.Name)
				}
				if s.ConfigMap != nil {
					add("configmap", s.ConfigMap.Name)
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

// stalePods: pods (not of Jobs, not finished) that started before the last change of a Secret / ConfigMap they read,
// with the reason. podsJSON / secretsJSON / configMapsJSON: `kubectl get … -o json` lists.
func stalePods(podsJSON, secretsJSON, configMapsJSON []byte) (map[string]string, error) {
	var pods objList[podJSON]
	var secrets, cms objList[struct {
		Metadata k8sMeta `json:"metadata"`
	}]
	for _, x := range []struct {
		b []byte
		v any
	}{{podsJSON, &pods}, {secretsJSON, &secrets}, {configMapsJSON, &cms}} {
		if err := json.Unmarshal(x.b, x.v); err != nil {
			return nil, err
		}
	}
	changed := map[string]time.Time{}
	for _, s := range secrets.Items {
		changed["secret/"+s.Metadata.Name] = s.Metadata.changedAt()
	}
	for _, c := range cms.Items {
		changed["configmap/"+c.Metadata.Name] = c.Metadata.changedAt()
	}
	out := map[string]string{}
	for _, p := range pods.Items {
		if p.Status.StartTime == nil || p.Status.Phase == "Succeeded" || p.Status.Phase == "Failed" {
			continue
		}
		if len(p.Metadata.OwnerReferences) > 0 && p.Metadata.OwnerReferences[0].Kind == "Job" {
			continue
		}
		for _, ref := range p.refs() {
			if t, ok := changed[ref]; ok && t.After(*p.Status.StartTime) {
				out[p.Metadata.Name] = fmt.Sprintf("%s changed %s, pod started %s", ref, t.UTC().Format(time.RFC3339), p.Status.StartTime.UTC().Format(time.RFC3339))
				break
			}
		}
	}
	return out, nil
}

// replaceStalePods deletes the namespace's pods that run with an outdated Secret / ConfigMap (their controllers
// recreate them with the current values).
func (r *runner) replaceStalePods(ctx context.Context) int {
	get := func(kind string) ([]byte, error) {
		// managedFields carry the write times; kubectl hides them unless asked
		s, err := r.kubectl(ctx, "-n", r.ns, "get", kind, "-o", "json", "--show-managed-fields")
		return []byte(s), err
	}
	pj, err := get("pods")
	if err != nil {
		log.Printf("reset: stale config: %v", err)
		return 0
	}
	sj, err := get("secrets")
	if err != nil {
		log.Printf("reset: stale config: %v", err)
		return 0
	}
	cj, err := get("configmaps")
	if err != nil {
		log.Printf("reset: stale config: %v", err)
		return 0
	}
	stale, err := stalePods(pj, sj, cj)
	if err != nil {
		log.Printf("reset: stale config: %v", err)
		return 0
	}
	names := make([]string, 0, len(stale))
	for n := range stale {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		log.Printf("reset: replacing %s: started before its configuration changed (%s)", n, stale[n])
		if _, err := r.kubectl(ctx, "-n", r.ns, "delete", "pod", n, "--wait=false"); err != nil {
			log.Printf("reset: %v", err)
		}
	}
	return len(names)
}
