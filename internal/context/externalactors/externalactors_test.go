package externalactors

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

type fake struct {
	out map[string]string
	err map[string]error
}

func (f fake) Get(_ context.Context, ns, kind string) ([]byte, error) {
	if e := f.err[kind]; e != nil {
		return nil, e
	}
	return []byte(f.out[kind]), nil
}

func sym() *contract.Symptom {
	return &contract.Symptom{Target: contract.Target{Namespace: "shop", Name: "web"}, Annotations: map[string]string{"keep": "me"}}
}

func TestDocumentWhenAnActorExists(t *testing.T) {
	p := &Provider{Kinds: []string{"podchaos.chaos-mesh.org"}, F: fake{out: map[string]string{"podchaos.chaos-mesh.org": `{"items":[{"metadata":{"name":"kill-api","managedFields":[1]},` +
		`"spec":{"action":"pod-failure","selector":{"labelSelectors":{"app":"api"}},"duration":"10m"},"status":{"experiment":{"desiredPhase":"Run"}}}]}`}}}
	s := sym()
	if err := p.Enrich(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	d := s.Annotations[Annotation]
	for _, want := range []string{"podchaos.chaos-mesh.org/kill-api", "spec.action: pod-failure", "spec.selector.labelSelectors.app: api", "status.experiment.desiredPhase: Run", "who owns the object decides the fix"} {
		if !strings.Contains(d, want) {
			t.Errorf("missing %q in:\n%s", want, d)
		}
	}
	if strings.Contains(d, "managedFields") || s.Annotations["keep"] != "me" {
		t.Errorf("managed fields dropped, other annotations kept: %v", s.Annotations)
	}
}

func TestNoObjectsNoDocument(t *testing.T) {
	p := &Provider{Kinds: []string{"a.x.org"}, F: fake{out: map[string]string{"a.x.org": `{"items":[]}`}}}
	s := sym()
	if err := p.Enrich(context.Background(), s); err != nil || len(s.Annotations) != 1 {
		t.Errorf("annotations must be untouched: %v %v", s.Annotations, err)
	}
	if err := (&Provider{F: fake{}}).Enrich(context.Background(), s); err != nil || len(s.Annotations) != 1 {
		t.Error("no kinds, no document")
	}
}

func TestUnreadableKindIsSaidNotSkipped(t *testing.T) {
	p := &Provider{Kinds: []string{"a.x.org"}, F: fake{err: map[string]error{"a.x.org": fmt.Errorf("forbidden")}}}
	s := sym()
	if err := p.Enrich(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	if d := s.Annotations[Annotation]; !strings.Contains(d, "could not be read") || !strings.Contains(d, "not the same as none") {
		t.Errorf("an unreadable kind must be written: %q", d)
	}
}

func TestCaps(t *testing.T) {
	var items []string
	for i := 0; i < 9; i++ {
		items = append(items, fmt.Sprintf(`{"metadata":{"name":"o%d"},"spec":{"k":"v"}}`, i))
	}
	p := &Provider{Kinds: []string{"a.x.org"}, F: fake{out: map[string]string{"a.x.org": `{"items":[` + strings.Join(items, ",") + `]}`}}}
	s := sym()
	_ = p.Enrich(context.Background(), s)
	if d := s.Annotations[Annotation]; !strings.Contains(d, "+3 more objects") || strings.Contains(d, "o8") {
		t.Errorf("objects capped: %s", d)
	}
}
