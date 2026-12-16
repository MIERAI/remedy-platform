package server

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
)

type noCheckout struct{ n int }

func (f *noCheckout) Checkout(context.Context, string) (string, error) {
	f.n++
	return "", errors.New("no checkout in this test")
}

type noGet struct{}

func (noGet) Get(context.Context, string, ...string) ([]byte, error) {
	return nil, errors.New("no cluster")
}

// The check is only made for the symptom's own workload with a known culprit commit; otherwise it says why and asks
// nothing (no claim that the cause is gone).
func TestRevertedFieldsGuards(t *testing.T) {
	ctx := context.Background()
	base := func() port.Incident {
		return port.Incident{ID: "i", Symptom: contract.Symptom{Target: contract.Target{Kind: "k8s-workload", Repo: "/r", Namespace: "ns", Name: "api",
			Labels: map[string]string{contract.LabelRepoCommit: "0123456789ab"}}},
			Proposal: &contract.Proposal{Target: contract.Target{Namespace: "ns", Name: "api"}, Change: contract.FixSpec{Plugin: "gitops", Op: "revert-change"}}}
	}
	for name, mod := range map[string]func(*port.Incident){
		"no commit":    func(i *port.Incident) { delete(i.Symptom.Target.Labels, contract.LabelRepoCommit) },
		"commit none":  func(i *port.Incident) { i.Symptom.Target.Labels[contract.LabelRepoCommit] = "none" },
		"no repo":      func(i *port.Incident) { i.Symptom.Target.Repo = "" },
		"upstream":     func(i *port.Incident) { i.Proposal.Target.Name = "db" },
		"not workload": func(i *port.Incident) { i.Symptom.Target.Kind = "api" },
	} {
		f := &noCheckout{}
		inc := base()
		mod(&inc)
		if _, err := revertedFields(f, noGet{})(ctx, inc); err == nil || f.n != 0 {
			t.Errorf("%s: %v (checkouts %d)", name, err, f.n)
		}
	}
	f := &noCheckout{}
	if _, err := revertedFields(f, noGet{})(ctx, base()); err == nil || f.n != 1 || !strings.Contains(err.Error(), "checkout") {
		t.Errorf("checked: %v (checkouts %d)", err, f.n)
	}
}
