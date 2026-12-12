package kubeobj

import (
	"context"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/port"
)

type fake struct{ got []string }

func (f *fake) Get(_ context.Context, ns, kind string) ([]byte, error) {
	f.got = append(f.got, ns+"/"+kind)
	return []byte(`{"items":[
 {"metadata":{"name":"deny-api","managedFields":[{"x":"y"}],"annotations":{"kubectl.kubernetes.io/last-applied-configuration":"{...}"}},
  "spec":{"policyTypes":["Egress"],"egress":[{"to":[{"ipBlock":{"cidr":"10.0.0.0/8"}}]}],"token":"password=hunter2"}},
 {"metadata":{"name":"other"},"spec":{"policyTypes":["Ingress"]}}]}`), nil
}

func q(t *testing.T, s *Source, e string) (port.Result, error) {
	t.Helper()
	return s.Query(context.Background(), port.Query{Expr: e})
}

func TestListAndGrep(t *testing.T) {
	s := &Source{F: &fake{}}
	r, err := q(t, s, "kube:shop/networkpolicies:list")
	if err != nil || *r.Value != 2 || r.Text != "deny-api, other" {
		t.Fatalf("list: %+v %v", r, err)
	}
	r, err = q(t, s, "kube:shop/networkpolicies:grep:egress")
	if err != nil || *r.Value != 1 || !strings.Contains(r.Text, "deny-api: spec.egress[0].to[0].ipBlock.cidr: 10.0.0.0/8") {
		t.Fatalf("grep: %+v %v", r, err)
	}
	r, _ = q(t, s, "kube:shop/networkpolicies/other:grep:Egress")
	if *r.Value != 0 {
		t.Errorf("a named object only: %+v", r)
	}
}

func TestDroppedAndRedacted(t *testing.T) {
	s := &Source{F: &fake{}}
	for _, p := range []string{"managedFields", "last-applied"} {
		if r, _ := q(t, s, "kube:shop/networkpolicies:grep:"+p); *r.Value != 0 {
			t.Errorf("%s must not be readable: %+v", p, r)
		}
	}
	r, _ := q(t, s, "kube:shop/networkpolicies:grep:token")
	if strings.Contains(r.Text, "hunter2") {
		t.Errorf("not redacted: %q", r.Text)
	}
}

func TestRefusals(t *testing.T) {
	f := &fake{}
	s := &Source{F: f}
	for _, e := range []string{"kube:shop/secrets:list", "kube:shop/configmaps:grep:x", "kube:Shop/pods:list", "kube:shop/pods:grep:(", "kube:shop/pods", "kube:../pods:list"} {
		if _, err := q(t, s, e); err == nil {
			t.Errorf("%q must be refused", e)
		}
	}
	if len(f.got) != 0 {
		t.Errorf("a refused query must not reach the cluster: %v", f.got)
	}
}

func TestExtraKinds(t *testing.T) {
	f := &fake{}
	s := &Source{F: f, Extra: []string{"podchaos.chaos-mesh.org"}}
	if _, err := q(t, s, "kube:shop/podchaos.chaos-mesh.org:list"); err != nil {
		t.Fatalf("an added kind is readable: %v", err)
	}
	if _, err := q(t, &Source{F: f}, "kube:shop/podchaos.chaos-mesh.org:list"); err == nil {
		t.Error("not added = refused")
	}
	for _, bad := range []string{"secrets", "configmaps.v1", "Secrets", "a b", "serviceaccounts"} {
		if CheckExtra([]string{bad}) == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
	if CheckExtra([]string{"podchaos.chaos-mesh.org", "rollouts.argoproj.io"}) != nil {
		t.Error("custom resources are fine")
	}
}

func TestQueryLanguageHintOnlyWithExtraKinds(t *testing.T) {
	if strings.Contains((&Source{}).QueryLanguage(), "Extra kinds") {
		t.Error("no extra kinds, no hint")
	}
	h := (&Source{Extra: []string{"podchaos.chaos-mesh.org"}}).QueryLanguage()
	if !strings.Contains(h, "Extra kinds (podchaos.chaos-mesh.org)") || !strings.Contains(h, "before you name drift") {
		t.Errorf("hint missing: %s", h)
	}
}

func TestBroadReadsAnyKindButNeverSecrets(t *testing.T) {
	f := &fake{}
	s := &Source{F: f, Broad: true, Raw: true}
	for _, e := range []string{"kube:shop/configmaps:list", "kube:_/nodes:grep:taint", "kube:shop/storageclasses.storage.k8s.io:list"} {
		if _, err := q(t, s, e); err != nil {
			t.Errorf("%q must be readable in broad mode: %v", e, err)
		}
	}
	for _, e := range []string{"kube:shop/secrets:list", "kube:_/secrets:grep:x", "kube:shop/secrets.v1:list"} {
		if _, err := q(t, s, e); err == nil {
			t.Errorf("%q must be refused in every mode", e)
		}
	}
	if len(f.got) != 3 || f.got[1] != "_/nodes" {
		t.Errorf("cluster-wide is the namespace _: %v", f.got)
	}
	if _, err := q(t, &Source{F: &fake{}}, "kube:_/pods:list"); err == nil {
		t.Error("not broad: one namespace per query")
	}
	if !strings.Contains(s.QueryLanguage(), "any kind you could `kubectl get`") {
		t.Error("the query language says what broad allows")
	}
}
