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
