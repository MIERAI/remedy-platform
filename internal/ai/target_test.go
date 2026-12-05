package ai

import (
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

func claimHyp(accepted bool, queries ...string) contract.Hypothesis {
	h := contract.Hypothesis{Accepted: accepted}
	for _, q := range queries {
		h.Claims = append(h.Claims, contract.Claim{Evidence: contract.Evidence{Source: "prometheus", Query: q}})
	}
	return h
}

func TestEvidenceTarget(t *testing.T) {
	s := contract.Symptom{Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "frontend"}}
	for _, tc := range []struct {
		name string
		hyps []contract.Hypothesis
		want string // ns/name, "" = nil
	}{
		{"callee pods pending", []contract.Hypothesis{claimHyp(true, `sum(kube_pod_status_phase{namespace="shop",pod=~"users-.*",phase="Pending"})`)}, "shop/users"},
		{"callee pod by name", []contract.Hypothesis{claimHyp(true, `kube_pod_container_status_restarts_total{pod="users-7d9f8c6b5-x2k4p"}`)}, "shop/users"},
		{"statefulset pod", []contract.Hypothesis{claimHyp(true, `up{pod="db-0",namespace="data"}`)}, "data/db"},
		{"logs of the callee", []contract.Hypothesis{claimHyp(true, `logs:shop/users:grep:refused`)}, "shop/users"},
		// negatives: evidence about the subject (any label), two other objects, wide regex, rejected hypotheses
		{"subject too", []contract.Hypothesis{claimHyp(true, `rate(http_requests_total{service="frontend"}[5m])`, `kube_pod_status_ready{pod=~"users-.*"}`)}, ""},
		{"subject pod", []contract.Hypothesis{claimHyp(true, `kube_pod_container_status_restarts_total{namespace="shop",pod=~"frontend-.*"}`)}, ""},
		{"two others", []contract.Hypothesis{claimHyp(true, `up{pod=~"users-.*"}`, `up{deployment="cart"}`)}, ""},
		{"wide regex", []contract.Hypothesis{claimHyp(true, `up{pod=~"users|cart"}`)}, ""},
		{"rejected", []contract.Hypothesis{claimHyp(false, `up{pod=~"users-.*"}`)}, ""},
		{"no objects", []contract.Hypothesis{claimHyp(true, `sum(rate(errors_total[5m]))`)}, ""},
	} {
		got := EvidenceTarget(tc.hyps, s)
		g := ""
		if got != nil {
			g = got.Namespace + "/" + got.Name
		}
		if g != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, g, tc.want)
		}
	}
}

// The consistency check: with the fault elsewhere, a fix / mitigation on the subject is dropped (report only); a
// resync of the other object stays.
func TestEvidenceTargetDropsSubjectChanges(t *testing.T) {
	s := contract.Symptom{Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "frontend"}}
	hyps := []contract.Hypothesis{claimHyp(true, `kube_pod_status_phase{pod=~"users-.*",phase="Pending"}`)}
	d := contract.Diagnosis{Hypotheses: hyps, Fix: &contract.FixSpec{Plugin: "gitops", Op: "set-probe"},
		Mitigation: &contract.Mitigation{Fix: contract.FixSpec{Plugin: "gitops", Op: "rollback"}}}
	evidenceTarget(&d, s)
	if d.Target == nil || d.Target.Name != "users" || d.Fix != nil || d.Mitigation != nil || !strings.Contains(d.Reason, "shop/users") {
		t.Fatalf("%+v", d)
	}
	d = contract.Diagnosis{Hypotheses: hyps, Fix: &contract.FixSpec{Plugin: "gitops", Op: "resync", Fields: map[string]any{"kind": "Deployment", "name": "users"}}}
	evidenceTarget(&d, s)
	if d.Fix == nil {
		t.Fatal("resync of the other object dropped")
	}
	// evidence on the subject: nothing changes
	d = contract.Diagnosis{Hypotheses: []contract.Hypothesis{claimHyp(true, `up{pod=~"frontend-.*"}`)}, Fix: &contract.FixSpec{Plugin: "gitops", Op: "set-probe"}}
	evidenceTarget(&d, s)
	if d.Target != nil || d.Fix == nil {
		t.Fatalf("%+v", d)
	}
}

func verified(q, expect string) contract.Claim {
	return contract.Claim{Evidence: contract.Evidence{Source: "prometheus", Query: q}, Expect: expect, Rechecked: true, Holds: true}
}

func TestDependencyCheck(t *testing.T) {
	s := contract.Symptom{Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "frontend"}}
	dep := func(claims ...contract.Claim) contract.Diagnosis {
		return contract.Diagnosis{Conclusion: &contract.Conclusion{Category: "dependency_failure", Layer: contract.L0NoFix},
			Hypotheses: []contract.Hypothesis{{Accepted: true, Claims: claims}}}
	}
	for _, tc := range []struct {
		name string
		d    contract.Diagnosis
		want string // target name; "unknown" = downgraded
	}{
		{"callee error rate", dep(verified(`sum(rate(http_server_errors_total{service="users"}[5m]))`, "> 0.1")), "users"},
		{"failing calls seen from the caller", dep(verified(`sum(rate(client_requests_total{service="frontend",destination_workload="users",code=~"5.."}[5m]))`, "> 1")), "users"},
		{"callee down", dep(verified(`sum(kube_deployment_status_replicas_available{deployment="db"})`, "== 0")), "db"},
		{"callee latency", dep(verified(`histogram_quantile(0.99, sum by (le) (rate(rpc_duration_seconds_bucket{job="geo"}[5m])))`, "> 0.5")), "geo"},
		{"logs of refused calls", dep(contract.Claim{Evidence: contract.Evidence{Source: "logs", Query: `logs:shop/frontend:grep:connection refused`}, Expect: "contains connection refused", Rechecked: true, Holds: true}), "unknown"},
		// negatives: the caller itself is at fault — only claims about the caller; a healthy callee (claim that it is
		// fine, or a failing claim that did not hold); infra jobs; two dependencies
		{"caller at fault", dep(verified(`sum(rate(http_server_errors_total{service="frontend"}[5m]))`, "> 0.1"), verified(`kube_pod_container_status_restarts_total{pod=~"frontend-.*"}`, "> 3")), "unknown"},
		{"healthy callee", dep(verified(`sum(rate(http_server_errors_total{service="users"}[5m]))`, "< 0.01")), "unknown"},
		{"callee claim did not hold", dep(contract.Claim{Evidence: contract.Evidence{Query: `sum(rate(errors_total{service="users"}[5m]))`}, Expect: "> 0.1", Rechecked: true, Holds: false}), "unknown"},
		{"infra job", dep(verified(`up{job="kube-state-metrics"}`, "== 0")), "unknown"},
		{"two dependencies", dep(verified(`rate(errors_total{service="users"}[5m])`, "> 0.1"), verified(`rate(errors_total{service="cart"}[5m])`, "> 0.1")), "unknown"},
	} {
		d := tc.d
		dependencyCheck(&d, s)
		got := "unknown"
		if d.Conclusion.Category != "dependency_failure" {
			t.Errorf("%s: category changed to %s", tc.name, d.Conclusion.Category)
		}
		if d.Target != nil {
			got = d.Target.Name
		} else if !strings.Contains(d.Reason, "dependency") && !strings.Contains(d.Reason, "依赖") {
			t.Errorf("%s: no target and no reason", tc.name)
		}
		if got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
	// other categories untouched
	d := contract.Diagnosis{Conclusion: &contract.Conclusion{Category: "cpu_saturation"}}
	dependencyCheck(&d, s)
	if d.Conclusion.Category != "cpu_saturation" {
		t.Fatal("touched")
	}
}

// The kube_state fact names the broken dependency when no claim does; a healthy-dependency fact does not move the target.
func TestDependencyCheckKubeFact(t *testing.T) {
	d := contract.Diagnosis{Conclusion: &contract.Conclusion{Category: "dependency_failure"}}
	s := contract.Symptom{Target: contract.Target{Namespace: "shop", Name: "frontend", Labels: map[string]string{"remedy_k8s_dep_broken_name": "users"}}}
	dependencyCheck(&d, s)
	if d.Target == nil || d.Target.Name != "users" || d.Target.Kind != "Service" {
		t.Fatalf("%+v", d.Target)
	}
	d = contract.Diagnosis{Conclusion: &contract.Conclusion{Category: "dependency_failure"}}
	s.Target.Labels["remedy_k8s_dep_broken_name"] = "none"
	dependencyCheck(&d, s)
	if d.Target != nil {
		t.Fatalf("target moved without a fact: %+v", d.Target)
	}
}
