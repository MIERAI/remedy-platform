package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/MIERAI/remedy-platform/internal/context/kubestate"
	"github.com/MIERAI/remedy-platform/internal/context/workloadspec"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/fixer/gitops"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// revertedFields (verify.revert_cause): verify.Verifier.Reverted — what of the culprit commit's change to the workload
// is still live after a revert-change. The culprit is the commit the diagnosis saw (the symptom's
// contract.LabelRepoCommit, written by workload_spec); the repository (checked out now, the revert merged) gives the
// workload before the commit, at it and now; the cluster (kube_state's getter, read-only) gives the live object.
// gitops.RevertRemaining compares field by field. An error = the check cannot be made (no claim).
func revertedFields(f workloadspec.Checkouter, get kubestate.Getter) func(context.Context, port.Incident) ([]string, error) {
	return func(ctx context.Context, inc port.Incident) ([]string, error) {
		t := inc.Symptom.Target
		if t.Kind != "k8s-workload" || t.Repo == "" || t.Namespace == "" || t.Name == "" {
			return nil, errors.New("not a workload with a gitops repository")
		}
		if p := inc.Proposal.Target; p.Name != "" && (p.Name != t.Name || p.Namespace != t.Namespace) {
			return nil, fmt.Errorf("the revert targets %s/%s, not the symptom's workload (its culprit commit is not known here)", p.Namespace, p.Name)
		}
		commit := t.Labels[contract.LabelRepoCommit]
		if commit == "" || commit == "none" {
			return nil, errors.New("the diagnosis saw no culprit commit")
		}
		dir, err := f.Checkout(ctx, t.Repo)
		if err != nil {
			return nil, fmt.Errorf("checkout: %w", err)
		}
		defer os.RemoveAll(dir)
		c, err := gitops.RenderCommit(dir, t.Namespace, t.Name, commit)
		if err != nil {
			return nil, err
		}
		kind, _ := c.Now["kind"].(string)
		resource := map[string]string{"Deployment": "deployments", "StatefulSet": "statefulsets", "DaemonSet": "daemonsets"}[kind]
		if resource == "" {
			return nil, fmt.Errorf("workload kind %q is not compared", kind)
		}
		raw, err := get.Get(ctx, t.Namespace, resource)
		if err != nil {
			return nil, err
		}
		var list struct {
			Items []map[string]any `json:"items"`
		}
		if err := json.Unmarshal(raw, &list); err != nil {
			return nil, fmt.Errorf("live objects: %w", err)
		}
		var live map[string]any
		for _, o := range list.Items {
			if md, _ := o["metadata"].(map[string]any); o["kind"] == kind && md["name"] == t.Name {
				live = o
			}
		}
		return gitops.RevertRemaining(c, live), nil
	}
}
