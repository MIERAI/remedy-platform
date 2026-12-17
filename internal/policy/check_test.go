package policy

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
)

func diag(fix *contract.FixSpec, mit *contract.FixSpec) *contract.Diagnosis {
	d := &contract.Diagnosis{By: "rule", Reason: "r",
		Conclusion: &contract.Conclusion{Category: "probe_misconfiguration", Where: "probe", Layer: contract.L1Config}, Fix: fix}
	if mit != nil {
		d.Mitigation = &contract.Mitigation{Fix: *mit}
	}
	return d
}

// A diagnosis the policy allows is left exactly as it was (the gate changes nothing on today's paths).
func TestCheckPassesUnchanged(t *testing.T) {
	ae := &contract.FixSpec{Plugin: "api-factory", Op: "append-example", NeedsHuman: []string{"结果"}}
	for _, d := range []*contract.Diagnosis{
		diag(&contract.FixSpec{Plugin: "gitops", Op: "set-probe"}, &contract.FixSpec{Plugin: "gitops", Op: "rollback"}),
		diag(ae, nil),
		{Reason: "no conclusion"},
	} {
		before := *d
		if es := (&Gate{Allow: &decide.AllowPolicy{}, Repeat: &decide.RepeatLimit{Limit: 2, Window: time.Hour}}).Check(d,
			func(contract.FixSpec, time.Duration) int { return 1 }, func(time.Duration) int { return 9 }); es != nil || !reflect.DeepEqual(before, *d) {
			t.Errorf("changed: %+v → %+v (%v)", before, *d, es)
		}
	}
}

// The counter-examples the gate must refuse, whoever produced the change.
func TestCheckRefuses(t *testing.T) {
	type tc struct {
		name    string
		g       Gate
		d       *contract.Diagnosis
		tried   int
		fixGone bool   // the root fix dropped, report only
		mitRO   bool   // the mitigation report only
		reason  string // in the diagnosis's or the mitigation's reason
	}
	for _, c := range []tc{
		{name: "mitigation-only op as a root fix", d: diag(&contract.FixSpec{Plugin: "gitops", Op: "rollback"}, nil),
			fixGone: true, reason: "gitops/rollback is a mitigation, never a root fix"},
		{name: "scale-out as a root fix", d: diag(&contract.FixSpec{Plugin: "gitops", Op: "scale-out"}, nil), fixGone: true, reason: "never a root fix"},
		{name: "human field filled (root)", d: diag(&contract.FixSpec{Plugin: "api-factory", Op: "append-example", Fields: map[string]any{"结果": "x"}}, nil),
			fixGone: true, reason: "(结果)"},
		{name: "human field filled (mitigation)", d: diag(&contract.FixSpec{Plugin: "gitops", Op: "set-probe"},
			&contract.FixSpec{Plugin: "api-factory", Op: "append-example"}), mitRO: true, reason: "(结果)"},
		{name: "configured addition", g: Gate{Ops: &Ops{NeedsHuman: map[string][]string{"gitops/set-replicas": {"value"}}}},
			d: diag(&contract.FixSpec{Plugin: "gitops", Op: "set-replicas"}, nil), fixGone: true, reason: "(value)"},
		{name: "allow-list", g: Gate{Allow: &decide.AllowPolicy{Default: []string{"revert"}}},
			d: diag(&contract.FixSpec{Plugin: "gitops", Op: "set-probe"}, nil), fixGone: true, reason: "action_policy.allow"},
		{name: "allow-list needs_human", g: Gate{Allow: &decide.AllowPolicy{NeedsHuman: true}},
			d: diag(&contract.FixSpec{Plugin: "gitops", Op: "set-probe", NeedsHuman: []string{"port"}}, nil), fixGone: true, reason: "human must fill (port)"},
		{name: "allow-list mitigation", g: Gate{Allow: &decide.AllowPolicy{Mitigations: []string{}}},
			d: diag(&contract.FixSpec{Plugin: "gitops", Op: "set-probe"}, &contract.FixSpec{Plugin: "gitops", Op: "rollback"}), mitRO: true, reason: "mitigations"},
		{name: "no conclusion, mitigation-only op as a root fix", d: &contract.Diagnosis{Fix: &contract.FixSpec{Plugin: "gitops", Op: "rollback"}},
			fixGone: true, reason: "never a root fix"},
		{name: "no conclusion, human field filled", d: &contract.Diagnosis{Fix: &contract.FixSpec{Plugin: "api-factory", Op: "append-example", Fields: map[string]any{"结果": "x"}}},
			fixGone: true, reason: "(结果)"},
		{name: "no conclusion, human field filled (mitigation)", d: &contract.Diagnosis{Mitigation: &contract.Mitigation{Fix: contract.FixSpec{Plugin: "api-factory", Op: "append-example"}}},
			mitRO: true, reason: "(结果)"},
		{name: "repeat limit", g: Gate{Repeat: &decide.RepeatLimit{Limit: 1, Window: time.Hour}}, tried: 1,
			d: diag(&contract.FixSpec{Plugin: "gitops", Op: "set-probe"}, nil), fixGone: true},
	} {
		es := c.g.Check(c.d, func(contract.FixSpec, time.Duration) int { return c.tried }, nil)
		if c.fixGone != (c.d.Fix == nil && c.d.ReportOnly) {
			t.Errorf("%s: fix %+v report-only %v", c.name, c.d.Fix, c.d.ReportOnly)
		}
		if c.mitRO != (c.d.Mitigation != nil && c.d.Mitigation.ReportOnly) {
			t.Errorf("%s: mitigation %+v", c.name, c.d.Mitigation)
		}
		why := c.d.Reason
		if c.d.Mitigation != nil {
			why += " | " + c.d.Mitigation.Reason
		}
		if !strings.Contains(why, c.reason) {
			t.Errorf("%s: reason %q, want %q", c.name, why, c.reason)
		}
		if c.name == "repeat limit" && len(es) != 1 {
			t.Errorf("repeat limit: escalations %v", es)
		}
	}
}

func TestLab(t *testing.T) {
	if err := Lab("x", true, "synthetic", "pr", true); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		lab        bool
		class, mod string
		need       bool
		want       string
	}{
		{false, "synthetic", "pr", true, "lab: true"},
		{true, "production", "pr", true, "data_class: synthetic (it is production)"},
		{true, "personal", "pr", false, "data_class: synthetic (it is personal)"},
		{true, "synthetic", "report-only", true, `mode: pr (it is "report-only")`},
	} {
		if err := Lab("x", c.lab, c.class, c.mod, c.need); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v", c, err)
		}
	}
	if err := Lab("x", true, "synthetic", "report-only", false); err != nil {
		t.Fatal("verify windows need no mode:", err)
	}
}
