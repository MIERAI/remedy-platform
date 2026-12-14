package diagnose

import (
	"context"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/rule"
	"github.com/MIERAI/remedy-platform/internal/source/casesrc"
)

// fixes_2026_12_14.stray_over_drift: the drift-resync rule matches; a stray object that names the drifted object (the
// kube_state label) turns the conclusion into the stray object, report-only, no resync. A stray that names another
// object, or no label (the switch off), leaves the resync as it was.
func TestStrayOverDrift(t *testing.T) {
	set, err := rule.LoadDir("../../rules")
	if err != nil {
		t.Fatal(err)
	}
	c, err := LoadCase("../../testdata/cases/k8s-drift-scaled-to-zero.json")
	if err != nil {
		t.Fatal(err)
	}
	run := func(label string) (string, string, bool, string, string) {
		t.Helper()
		s := c.Symptom
		l := map[string]string{}
		for k, v := range s.Target.Labels {
			l[k] = v
		}
		if label != "" {
			l["remedy_k8s_stray_drives"] = label
		}
		s.Target.Labels = l
		e := &Engine{Rules: set, Sources: casesrc.NewSources(c), Now: func() time.Time { return s.StartsAt }}
		d, err := e.Diagnose(context.Background(), s)
		if err != nil {
			t.Fatal(err)
		}
		op, target := "", ""
		if d.Fix != nil {
			op = d.Fix.Op
		}
		if d.Target != nil {
			target = d.Target.Kind + "/" + d.Target.Name
		}
		return d.Conclusion.Category, op, d.ReportOnly, target, d.Conclusion.Where
	}
	kind, name := c.Symptom.Target.Labels["remedy_k8s_drift_kind"], c.Symptom.Target.Labels["remedy_k8s_drift_name"]
	if cat, op, ro, _, _ := run(""); cat != "config_drift" || op != "resync" || ro {
		t.Fatalf("no label: %s %s %v", cat, op, ro)
	}
	if cat, op, _, _, _ := run("CronJob/x>Deployment/not-" + name); cat != "config_drift" || op != "resync" {
		t.Fatalf("a stray about another object: %s %s", cat, op)
	}
	cat, op, ro, target, where := run("CronJob/scaler>" + kind + "/" + name)
	if cat != "stray_object" || op != "" || !ro || target != "CronJob/scaler" || where != "stray_object" {
		t.Fatalf("stray drives the drift: %s %q %v %s %s", cat, op, ro, target, where)
	}
}
