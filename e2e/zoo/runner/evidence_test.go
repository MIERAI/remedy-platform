package main

import (
	"os"
	"strings"
	"testing"
)

func TestEvidenceOff(t *testing.T) {
	in := "mode: pr\ndb_state: {source: prometheus}\nactivity: {source: prometheus}\nkube_state: {kubeconfig: k, appliers: [a]}\nsignals: {source: prometheus}\n"
	out, err := evidenceOff(in)
	if err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{"db_state", "activity"} {
		if strings.Contains(out, gone) {
			t.Errorf("%s still in:\n%s", gone, out)
		}
	}
	for _, kept := range []string{"mode: pr", "signals:", "appliers:", "- blocked", "- strays"} {
		if !strings.Contains(out, kept) {
			t.Errorf("%q missing in:\n%s", kept, out)
		}
	}
	if _, err := evidenceOff("mode: pr\n"); err == nil {
		t.Error("a config without kube_state must be refused")
	}
}

// the exporter's queries are shipped twice (deploy/, and next to the zoo's manifest, which kustomize can only read
// from inside its own directory): they must stay the same file.
func TestExporterQueriesCopyIsCurrent(t *testing.T) {
	a, err := os.ReadFile("../../../deploy/postgres-exporter-queries.yaml")
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile("../gitops/storefront/base/postgres-exporter-queries.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if string(a) != string(b) {
		t.Error("e2e/zoo/gitops/storefront/base/postgres-exporter-queries.yaml differs from deploy/postgres-exporter-queries.yaml: cp it")
	}
}
