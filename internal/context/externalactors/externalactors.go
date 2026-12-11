// Package externalactors: the objects that act on the cluster from outside the repository, as a document the AI
// diagnoser always gets when one exists (design: domain diagnosis, workload domain). An experiment, a rollout
// controller or an operator's resource can change pods in place or make them fail while nothing in the repository
// changed; without a look at those objects the failure reads as drift or as a bad change, and the fix (resync,
// rollback) fights the actor. A prompt that says "check for external actors" was followed by 3 of 41 runs; a
// document that is simply there is not left to the model to remember.
//
// The operator names the kinds (custom resources, e.g. podchaos.chaos-mesh.org); nothing here knows a product.
// Read-only `kubectl get` (kubeobj.Kubectl), one namespace (the symptom's), fields flattened, redacted and cut by
// kubeobj.Flatten. No object of any configured kind in the namespace: no document, labels and annotations are
// byte-identical to before. A kind that cannot be read is said, not skipped (not the same as "none").
package externalactors

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/source/kubeobj"
)

// Annotation: the document (the AI's "external_actors").
const Annotation = "remedy.external_actors"

// Limits.
const (
	maxObjects = 6  // objects shown per kind
	maxLines   = 16 // fields shown per object
)

// Provider: port.ContextProvider.
type Provider struct {
	F     kubeobj.Fetcher
	Kinds []string
}

// Enrich implements port.ContextProvider. Errors reading one kind are written into the document; they never fail the symptom.
func (p *Provider) Enrich(ctx context.Context, s *contract.Symptom) error {
	ns := s.Target.Namespace
	if ns == "" || len(p.Kinds) == 0 {
		return nil
	}
	var b strings.Builder
	n := 0
	for _, kind := range p.Kinds {
		raw, err := p.F.Get(ctx, ns, kind)
		if err != nil {
			fmt.Fprintf(&b, "  %s: could not be read (%v): this is not the same as none\n", kind, err)
			n++
			continue
		}
		var list struct {
			Items []map[string]any `json:"items"`
		}
		if json.Unmarshal(raw, &list) != nil {
			continue
		}
		for i, it := range list.Items {
			if i >= maxObjects {
				fmt.Fprintf(&b, "  %s: +%d more objects\n", kind, len(list.Items)-maxObjects)
				break
			}
			n++
			md, _ := it["metadata"].(map[string]any)
			name, _ := md["name"].(string)
			fmt.Fprintf(&b, "  %s/%s\n", kind, name)
			lines := 0
			for _, l := range kubeobj.Flatten(it) {
				if !(strings.HasPrefix(l, "spec.") || strings.HasPrefix(l, "status.")) {
					continue
				}
				if lines++; lines > maxLines {
					b.WriteString("    … more fields left out\n")
					break
				}
				fmt.Fprintf(&b, "    %s\n", l)
			}
		}
	}
	if n == 0 {
		return nil
	}
	ann := make(map[string]string, len(s.Annotations)+1)
	for k, v := range s.Annotations {
		ann[k] = v
	}
	ann[Annotation] = fmt.Sprintf("Objects that act on namespace %s from outside the repository (kinds: %s). What each targets and its state; a workload whose pods were "+
		"changed in place, or fail while the repository did not change, may be acted on by one of them, and then who owns the object decides the fix:\n%s",
		ns, strings.Join(p.Kinds, ", "), b.String())
	s.Annotations = ann
	return nil
}
