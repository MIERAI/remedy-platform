package diagnose

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/rule"
	"github.com/MIERAI/remedy-platform/internal/source/casesrc"
)

// TestRuleFixThroughTemplates: a rule's gitops fix for a template category is built by the fix template
// (values normalized, ranges checked); a value the template refuses leaves the conclusion without a fix.
func TestRuleFixThroughTemplates(t *testing.T) {
	set, err := rule.LoadDir("../../rules")
	if err != nil {
		t.Fatal(err)
	}
	diag := func(id string, edit func(map[string]string)) (string, string, string) {
		c, err := LoadCase("../../testdata/cases/" + id + ".json")
		if err != nil {
			t.Fatal(err)
		}
		if edit != nil {
			edit(c.Symptom.Target.Labels)
		}
		e := &Engine{Rules: set, Sources: casesrc.NewSources(c), Now: func() time.Time { return c.Symptom.StartsAt }}
		d, err := e.Diagnose(context.Background(), c.Symptom)
		if err != nil {
			t.Fatal(err)
		}
		if d.Fix == nil {
			return "", "", d.Reason
		}
		return d.Fix.Op, fmt.Sprintf("%v %v", d.Fix.Value, d.Fix.Fields), d.Reason
	}
	if op, v, _ := diag("traffic-spike-web-throttled", nil); op != "set-replicas" || !strings.HasPrefix(v, "8 ") {
		t.Fatalf("traffic spike: %s %s", op, v)
	}
	if op, v, _ := diag("probe-liveness-wrong-path", nil); op != "set-probe" ||
		v != "<nil> map[container:api failure_threshold:3 path:/healthz period_seconds:10 probe:liveness]" {
		t.Fatalf("probe: %s %s", op, v)
	}
	// a path the template refuses (from a manifest: untrusted) → no fix, the reason says why
	op, _, reason := diag("probe-liveness-wrong-path", func(l map[string]string) { l["remedy_probe_readiness_path"] = "/x y" })
	if op != "" || !strings.Contains(reason, "set-probe") {
		t.Fatalf("refused template: %q %q", op, reason)
	}
}
