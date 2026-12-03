package propose

import (
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

func gitopsSymptom() contract.Symptom {
	return contract.Symptom{Schema: contract.SchemaSymptom, ID: "sym-oom", Kind: "availability-burn",
		Target:   contract.Target{Kind: "k8s-workload", Name: "api", Namespace: "storefront-prod", Repo: "/r"},
		StartsAt: t0, Summary: "api 容器反复 OOMKilled(最近 1 小时 6 次)"}
}

func gitopsDiagnosis(category string, fix contract.FixSpec, v *contract.VerifySpec) contract.Diagnosis {
	return contract.Diagnosis{By: "ai", Model: "claude-opus-5-5",
		Hypotheses: []contract.Hypothesis{{Accepted: true, Claims: []contract.Claim{
			{Evidence: contract.Evidence{Name: "oom_kills_1h", Source: "prometheus", Query: `sum(increase(kube_pod_container_status_restarts_total{namespace="storefront-prod",container="api"}[1h]))`, Window: "1h", Value: f64(6), At: t0}},
			{Evidence: contract.Evidence{Name: "working_set_over_limit", Source: "prometheus", Query: `max(container_memory_working_set_bytes{namespace="storefront-prod",container="api"}) / max(kube_pod_container_resource_limits{namespace="storefront-prod",container="api",resource="memory"})`, Value: f64(0.98), At: t0}},
		}}},
		Conclusion: &contract.Conclusion{Cause: "内存上限 64Mi 比稳定时的用量(约 62Mi)只高一点,流量高峰时超出被 OOMKilled", Category: category, Layer: contract.L1Config, Confidence: 0.82},
		Excludes:   []string{"L2-spec"},
		Fix:        &fix,
		Verify:     v,
		At:         t0}
}

func TestGitopsChangeText(t *testing.T) {
	cases := []struct {
		fix  contract.FixSpec
		want string
	}{
		{contract.FixSpec{Plugin: "gitops", Op: "set-resources", Fields: map[string]any{"limits.memory": "128Mi", "requests.memory": "32Mi"}},
			"[remedy] storefront-prod/api: 调整容器的资源(limits.memory 128Mi,requests.memory 32Mi)"},
		{contract.FixSpec{Plugin: "gitops", Op: "set-resources", Fields: map[string]any{"container": "api", "limits.cpu": "500m"}},
			"[remedy] storefront-prod/api: 调整容器 api 的资源(limits.cpu 500m)"},
		{contract.FixSpec{Plugin: "gitops", Op: "set-probe", Fields: map[string]any{"probe": "liveness", "period_seconds": 30.0, "failure_threshold": 5.0}},
			"[remedy] storefront-prod/api: 调整存活(liveness)探针(periodSeconds 30,failureThreshold 5)"},
		{contract.FixSpec{Plugin: "gitops", Op: "set-replicas", Value: 3.0},
			"[remedy] storefront-prod/api: 副本数改成 3"},
	}
	for _, tc := range cases {
		p, err := Build("inc-1", gitopsSymptom(), gitopsDiagnosis("resource_limit_misconfiguration", tc.fix, nil), nil, t0)
		if err != nil {
			t.Fatal(err)
		}
		if got := Title(p); got != tc.want {
			t.Errorf("title = %q, want %q", got, tc.want)
		}
	}
}

// TestMemoryLeakMitigation: raising a memory limit is only a mitigation when the diagnosis says leak.
func TestMemoryLeakMitigation(t *testing.T) {
	mem := contract.FixSpec{Plugin: "gitops", Op: "set-resources", Fields: map[string]any{"limits.memory": "128Mi"}}
	v := &contract.VerifySpec{Source: "prometheus", Query: "q", Expect: "< 1", Within: "3d"}
	cases := []struct {
		category string
		fix      contract.FixSpec
		verify   *contract.VerifySpec
		want     *bool
	}{
		{"memory_leak", mem, v, ptr(true)},
		{"resource_limit_misconfiguration", mem, v, ptr(false)},
		{"memory_leak", contract.FixSpec{Plugin: "gitops", Op: "set-replicas", Value: 3.0}, v, ptr(false)},
		{"memory_leak", contract.FixSpec{Plugin: "gitops", Op: "set-resources", Fields: map[string]any{"requests.memory": "64Mi"}}, v, ptr(false)},
		{"memory_leak", mem, nil, nil}, // no spec: nothing to mark (gap: no generic default query)
	}
	for i, tc := range cases {
		p, err := Build("inc-1", gitopsSymptom(), gitopsDiagnosis(tc.category, tc.fix, tc.verify), nil, t0)
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case tc.want == nil && p.Verify != nil:
			t.Errorf("%d: verify = %+v, want nil", i, p.Verify)
		case tc.want != nil && (p.Verify == nil || p.Verify.Mitigation != *tc.want):
			t.Errorf("%d: verify = %+v, want mitigation %v", i, p.Verify, *tc.want)
		}
	}
	if v.Mitigation {
		t.Fatal("the diagnosis's spec was modified in place")
	}
}

func ptr(b bool) *bool { return &b }

func TestBodyGoldenGitops(t *testing.T) {
	fix := contract.FixSpec{Plugin: "gitops", Op: "set-resources", Fields: map[string]any{"container": "api", "limits.memory": "128Mi"}}
	v := &contract.VerifySpec{Source: "prometheus", Query: `sum(increase(kube_pod_container_status_restarts_total{namespace="$namespace",container="api"}[1h]))`,
		Expect: "== 0", Within: "3d", Hold: "24h",
		Cause: &contract.VerifyCheck{Source: "prometheus", Query: `deriv(container_memory_working_set_bytes{namespace="$namespace",container="api"}[6h])`, Expect: "< 1000"}}
	d := gitopsDiagnosis("memory_leak", fix, v)
	d.Conclusion.Cause = "工作集每小时稳定增长约 3Mi,直到碰到 64Mi 的上限被 OOMKilled(疑似泄漏);先调大上限止血"
	p, err := Build("inc-20261201-0007", gitopsSymptom(), d, nil, t0)
	if err != nil {
		t.Fatal(err)
	}
	body := Body(p, BodyInput{Symptom: gitopsSymptom(),
		FixSummary: "storefront 的 prod 环境: Deployment/api 容器 api: limits.memory 64Mi → 128Mi(写在 storefront/overlays/prod/patch-api.yaml;只改这个环境,base 和其他环境不变)"})
	if !strings.Contains(body, "这个修法只是止血") || !strings.Contains(body, "原因信号") {
		t.Fatal(body)
	}
	golden(t, "body-gitops.md", "# "+Title(p)+"\n\n"+body)
}
