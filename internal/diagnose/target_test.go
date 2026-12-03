package diagnose

import (
	"context"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/rule"
)

// The diagnosed entity is recorded with the diagnosis (report-only too): the drifted dependency / the misrouting
// Service, not the symptom's caller; rules without a target leave it to the symptom's.
func TestRuleDiagnosisRecordsTarget(t *testing.T) {
	set, err := rule.LoadDir("../../rules")
	if err != nil {
		t.Fatal(err)
	}
	cases, err := LoadCases("../../testdata/cases")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"k8s-drift-scaled-to-zero": "Deployment/catalog", "k8s-service-selector-recent": "Service/catalog",
		"k8s-service-port-suspect-no-traffic": "Service/catalog", "k8s-pending-pvc-missing": ""}
	for _, c := range cases {
		w, ok := want[c.ID]
		if !ok {
			continue
		}
		r := RunCase(context.Background(), set, c)
		got := ""
		if tg := r.Diagnosis.Target; tg != nil {
			got = tg.Kind + "/" + tg.Name
			if tg.Namespace != c.Symptom.Target.Namespace {
				t.Errorf("%s: namespace %q", c.ID, tg.Namespace)
			}
		}
		if got != w {
			t.Errorf("%s: target %q, want %q", c.ID, got, w)
		}
		delete(want, c.ID)
	}
	if len(want) > 0 {
		t.Fatalf("cases not found: %v", want)
	}
}
