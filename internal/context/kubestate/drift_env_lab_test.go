package kubestate

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
)

// Values the tests look for in every output: the secret-looking one must never appear anywhere; the harmless ones
// only in the Drift / Env changed line of the k8s_state text (the display rule of drift_env.go, unchanged).
const (
	labSecretLive    = "postgres://u:livepw9@db/x"
	labSecretDesired = "postgres://u:repopw7@db/x"
)

// labObjs: worker's WORK_TIME (harmless values) and DATABASE_URL (a secret-looking value) changed live 10 minutes before
// the symptom, FROM_SECRET replaced by a reference; web annotated live (the control scenario's harmless live object:
// metadata only, no pod template change). With env: false, worker is exactly as declared.
func labObjs(env bool) (map[string][]map[string]any, func(context.Context, contract.Symptom) ([]map[string]any, error)) {
	written := t0.Add(-10 * time.Minute).Format(time.RFC3339)
	workTime, dbURL := "100ms", labSecretDesired
	fromSecret := map[string]any{"name": "FROM_SECRET", "value": "plain"}
	if env {
		workTime, dbURL = "45s", labSecretLive
		fromSecret = map[string]any{"name": "FROM_SECRET", "valueFrom": map[string]any{"secretKeyRef": map[string]any{"name": "s", "key": "k"}}}
	}
	workload := func(name string, ann map[string]any, envs []any) map[string]any {
		return map[string]any{"kind": "Deployment",
			"metadata": map[string]any{"name": name, "namespace": "shop", "annotations": ann, "managedFields": []any{map[string]any{"time": written}}},
			"spec": map[string]any{"replicas": 1, "selector": map[string]any{"matchLabels": map[string]any{"app": name}},
				"template": map[string]any{"metadata": map[string]any{"labels": map[string]any{"app": name}},
					"spec": map[string]any{"containers": []any{map[string]any{"name": name, "image": "shop/" + name + ":1", "env": envs}}}}},
			"status": map[string]any{"replicas": 1, "readyReplicas": 1, "availableReplicas": 1, "updatedReplicas": 1}}
	}
	objs := map[string][]map[string]any{"items": {
		workload("worker", nil, []any{
			map[string]any{"name": "WORK_TIME", "value": workTime},
			map[string]any{"name": "DATABASE_URL", "value": dbURL},
			fromSecret}),
		workload("web", map[string]any{"owner": "storefront-team"}, []any{map[string]any{"name": "PORT", "value": "8080"}}),
	}}
	desired := []map[string]any{}
	for _, d := range []struct {
		name string
		envs []any
	}{
		{"worker", []any{
			map[string]any{"name": "WORK_TIME", "value": "100ms"},
			map[string]any{"name": "DATABASE_URL", "value": labSecretDesired},
			map[string]any{"name": "FROM_SECRET", "value": "plain"}}},
		{"web", []any{map[string]any{"name": "PORT", "value": "8080"}}},
	} {
		desired = append(desired, map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": map[string]any{"name": d.name},
			"spec": map[string]any{"replicas": 1, "template": map[string]any{"spec": map[string]any{"containers": []any{
				map[string]any{"name": d.name, "image": "shop/" + d.name + ":1", "env": d.envs}}}}}})
	}
	return objs, func(context.Context, contract.Symptom) ([]map[string]any, error) { return desired, nil }
}

// labEnrich: the symptom after the provider, and what it logged.
func labEnrich(t *testing.T, envValueDrift, env bool, target string) (contract.Symptom, string) {
	t.Helper()
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(prev)
	objs, desired := labObjs(env)
	p := &Provider{Get: &fake{objs: objs}, Desired: desired, EnvValueDrift: envValueDrift, Now: func() time.Time { return t0 }}
	s := contract.Symptom{ID: "sym-1", Kind: "freshness-burn", StartsAt: t0.Add(-5 * time.Minute),
		Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: target}}
	if err := p.Enrich(context.Background(), &s); err != nil {
		t.Fatal(err)
	}
	return s, logs.String()
}

func TestEnvValueDriftByTier(t *testing.T) {
	drifted := &contract.Conclusion{Category: "config_drift", Layer: contract.L1Config}
	for _, c := range []struct {
		name          string
		envValueDrift bool // the provider as the tier configures it (decide.TierDiff.EnvValueDrift)
		tier          decide.Tier
		wantDrift     string
		wantDriftEnv  string // "" = label absent
		wantResync    bool
		wantLog       bool
	}{
		{"default tier: env values are evidence only, report", false, decide.TierDefault, "0", "", false, false},
		{"lab tier: env values are drift, resync of that object", true, decide.TierLab, "1", "2", true, true},
		// a lab provider's facts reaching a default-tier decision (never wired so): still no resync
		{"default decision over lab facts: no resync", true, decide.TierDefault, "1", "2", false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := c.tier.Diff().EnvValueDrift; got != (c.tier == decide.TierLab) {
				t.Fatalf("difference table: %v", got)
			}
			s, logs := labEnrich(t, c.envValueDrift, true, "worker")
			l, txt := s.Target.Labels, s.Annotations[AnnotationState]
			if l[LabelDrift] != c.wantDrift || l[LabelDriftEnv] != c.wantDriftEnv || l[LabelEnvChanged] != "3" {
				t.Fatalf("labels drift=%q drift_env=%q env_changed=%q: %v", l[LabelDrift], l[LabelDriftEnv], l[LabelEnvChanged], l)
			}
			fix := axisrules.PlatformFix(c.tier, drifted, s)
			if (fix != nil) != c.wantResync {
				t.Fatalf("platform fix %+v, want resync %v", fix, c.wantResync)
			}
			fixJSON, _ := json.Marshal(fix)
			if c.wantResync {
				if fix.Plugin != "gitops" || fix.Op != "resync" || fix.Fields["kind"] != "Deployment" || fix.Fields["name"] != "worker" ||
					len(fix.Fields) != 2 || fix.Value != nil || fix.Path != "" {
					t.Errorf("resync must name the object only (no path, no value): %s", fixJSON)
				}
				if l[LabelDriftKind] != "Deployment" || l[LabelDriftName] != "worker" ||
					l[LabelDriftDiffs] != "container worker env DATABASE_URL differs from the repository; container worker env WORK_TIME differs from the repository" {
					t.Errorf("drift labels %v", l)
				}
				if !strings.Contains(txt, "env WORK_TIME differs from the repository = 45s live (repository: 100ms)") ||
					strings.Contains(txt, "Env changed live: Deployment worker container worker env WORK_TIME") {
					t.Errorf("the Drift line carries the harmless values once:\n%s", txt)
				}
				if !strings.Contains(txt, "Env changed live: Deployment worker container worker env FROM_SECRET") {
					t.Errorf("a reference stays evidence only:\n%s", txt)
				}
			} else if !c.envValueDrift {
				if !strings.Contains(txt, "Env changed live: Deployment worker container worker env WORK_TIME = 45s live (repository: 100ms)") ||
					strings.Contains(txt, "differs from the repository = ") {
					t.Errorf("default tier text:\n%s", txt)
				}
			}
			if c.wantLog != strings.Contains(logs, "LAB ONLY: action_policy.tier lab: env values changed live counted as drift") {
				t.Errorf("lab log %v, got:\n%s", c.wantLog, logs)
			}
			if c.wantLog && !strings.Contains(logs, "variables=\"[worker/DATABASE_URL worker/WORK_TIME]\"") {
				t.Errorf("the log names the variables:\n%s", logs)
			}
			// no value anywhere it must not be: the secret-looking ones nowhere, the harmless ones only in the text
			labelsJSON, _ := json.Marshal(l)
			for _, v := range []string{labSecretLive, labSecretDesired, "livepw9", "repopw7"} {
				for where, out := range map[string]string{"labels": string(labelsJSON), "text": txt, "fix": string(fixJSON), "logs": logs} {
					if strings.Contains(out, v) {
						t.Errorf("value %q in the %s", v, where)
					}
				}
			}
			for _, v := range []string{"45s", "100ms"} {
				for where, out := range map[string]string{"labels": string(labelsJSON), "fix": string(fixJSON), "logs": logs} {
					if strings.Contains(out, v) {
						t.Errorf("value %q in the %s", v, where)
					}
				}
			}
		})
	}
}

// The control scenario control-harmless-live-objects (an annotation on deploy/web, a ConfigMap, a finished Job) and an
// incident without env changes: the lab tier changes nothing — labels and text byte for byte as the default tier's,
// no drift, no log.
func TestEnvValueDriftLabTierNoEnvChangeIsDefault(t *testing.T) {
	for _, target := range []string{"web", "worker"} {
		def, defLogs := labEnrich(t, false, false, target)
		lab, labLogs := labEnrich(t, true, false, target)
		if !maps.Equal(def.Target.Labels, lab.Target.Labels) {
			t.Errorf("%s: labels differ:\n default %v\n lab     %v", target, def.Target.Labels, lab.Target.Labels)
		}
		if def.Annotations[AnnotationState] != lab.Annotations[AnnotationState] {
			t.Errorf("%s: text differs:\n%s\n---\n%s", target, def.Annotations[AnnotationState], lab.Annotations[AnnotationState])
		}
		if lab.Target.Labels[LabelDrift] != "0" || lab.Target.Labels[LabelDriftEnv] != "" || defLogs != "" || labLogs != "" {
			t.Errorf("%s: drift %q drift_env %q logs %q / %q", target, lab.Target.Labels[LabelDrift], lab.Target.Labels[LabelDriftEnv], defLogs, labLogs)
		}
		if f := axisrules.PlatformFix(decide.TierLab, &contract.Conclusion{Category: "config_drift", Layer: contract.L1Config}, lab); f != nil {
			t.Errorf("%s: resync without drift: %+v", target, f)
		}
	}
}
