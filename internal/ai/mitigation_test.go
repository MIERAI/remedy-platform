package ai

import (
	"context"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// The memory_leak gap (NEXT.md 15): the root is L3 (issue only), and the model can now add
// "raise the limit first" as a mitigation next to it.
func TestLeakWithMitigation(t *testing.T) {
	reply := strings.Replace(concludeLeak, `"fix":{`, `"mitigation":{"plugin":"gitops","op":"set-resources","fields":{"limits.memory":"1Gi"}},"fix":{`, 1)
	d, s := newDiag(t, "INC-1999.json", scripted(queryHeap, reply))
	r, err := d.Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	dg := r.Diagnosis
	if dg.Fix == nil || dg.Fix.Plugin != "issue" || dg.Conclusion.Layer != contract.L3Code {
		t.Fatalf("root %+v", dg.Fix)
	}
	if dg.Mitigation == nil || dg.Mitigation.Fix.Op != "set-resources" || dg.Mitigation.Fix.Fields["limits.memory"] != "1Gi" {
		t.Fatalf("mitigation %+v (%s)", dg.Mitigation, dg.Reason)
	}
	if !strings.Contains(d.Model.(*fakeModel).prompts[0], "MITIGATION") {
		t.Fatal("prompt does not explain mitigations")
	}
}

// A rollback without a recent image change is dropped (platform fact, not the model's word), and the
// diagnosis stands without it.
func TestRollbackNeedsRecentChange(t *testing.T) {
	reply := strings.Replace(concludeLeak, `"fix":{`, `"mitigation":{"plugin":"gitops","op":"rollback","fields":{"from":"x","to":"y"}},"fix":{`, 1)
	d, s := newDiag(t, "INC-1999.json", scripted(queryHeap, reply))
	r, _ := d.Run(context.Background(), s)
	if r.Diagnosis.Mitigation != nil || !strings.Contains(r.Diagnosis.Reason, "止血修法不能采用") || r.Diagnosis.Conclusion == nil {
		t.Fatalf("%+v %s", r.Diagnosis.Mitigation, r.Diagnosis.Reason)
	}
}

func changed(lead string) contract.Symptom {
	return contract.Symptom{Target: contract.Target{Labels: map[string]string{
		contract.LabelChange: "image", contract.LabelChangeLead: lead, contract.LabelChangeContainer: "api",
		contract.LabelChangeImageFrom: "r/api:old1", contract.LabelChangeImageTo: "r/api:new2",
		contract.LabelChangeTagFrom: "old1", contract.LabelChangeTagTo: "new2",
	}}}
}

func TestCheckMitigation(t *testing.T) {
	rb := contract.FixSpec{Plugin: "gitops", Op: "rollback", Fields: map[string]any{"from": "evil", "to": "evil2"}}
	m, err := CheckMitigation(rb, contract.L3Code, changed("240"))
	if err != nil {
		t.Fatal(err)
	}
	// the versions come from the platform's record, never from the model
	if m.Fix.Fields["from"] != "new2" || m.Fix.Fields["to"] != "old1" || m.Fix.Fields["container"] != "api" || !strings.Contains(m.Why, "4m0s") {
		t.Fatalf("%+v", m)
	}
	for _, tc := range []struct {
		name  string
		f     contract.FixSpec
		layer contract.Layer
		s     contract.Symptom
		msg   string
	}{
		{"old-change", rb, contract.L3Code, changed("7200"), "a rollback needs"},
		{"after-start", rb, contract.L3Code, changed("-60"), "a rollback needs"},
		{"no-context", rb, contract.L3Code, contract.Symptom{}, "没有最近变更的上下文"},
		{"other-container", contract.FixSpec{Plugin: "gitops", Op: "rollback", Fields: map[string]any{"container": "sidecar"}}, contract.L3Code, changed("60"), "container api"},
		{"l0", rb, contract.L0NoFix, changed("60"), "no mitigation for layer"},
		{"not-a-mitigation", contract.FixSpec{Plugin: "gitops", Op: "set-probe", Fields: map[string]any{"probe": "liveness"}}, contract.L1Config, changed("60"), "not a mitigation"},
		{"cpu-as-mitigation", contract.FixSpec{Plugin: "gitops", Op: "set-resources", Fields: map[string]any{"limits.cpu": "2"}}, contract.L1Config, changed("60"), "not allowed"},
		{"scale-out-too-big", contract.FixSpec{Plugin: "gitops", Op: "scale-out", Fields: map[string]any{"by": 20.0}}, contract.L1Config, changed("60"), "1..10"},
		{"issue", contract.FixSpec{Plugin: "issue", Op: "open-issue"}, contract.L3Code, changed("60"), "not a mitigation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := CheckMitigation(tc.f, tc.layer, tc.s); err == nil || !strings.Contains(err.Error(), tc.msg) {
				t.Fatalf("err = %v, want %q", err, tc.msg)
			}
		})
	}
	if m, err := CheckMitigation(contract.FixSpec{Plugin: "gitops", Op: "scale-out", Fields: map[string]any{"by": 2.0}}, contract.L1Config, contract.Symptom{}); err != nil || m.Fix.Fields["by"] != 2.0 {
		t.Fatalf("%+v %v", m, err)
	}
}

// Mitigation ops are never a root fix.
func TestMitigationOnlyOpsAreNotFixes(t *testing.T) {
	for _, op := range []string{"rollback", "scale-out"} {
		if _, err := ValidateFix(contract.FixSpec{Plugin: "gitops", Op: op, Fields: map[string]any{}}, contract.L1Config); err == nil || !strings.Contains(err.Error(), "mitigation") {
			t.Fatalf("%s accepted as a fix: %v", op, err)
		}
	}
	if got := strings.Join(MitigationOps(), ","); got != "gitops/rollback,gitops/scale-out,gitops/set-resources" {
		t.Fatal(got)
	}
}

type gateStub struct{ ok, mok bool }

func (g gateStub) Allow(context.Context, string, contract.Layer, string) (bool, string, error) {
	return g.ok, "root", nil
}
func (g gateStub) AllowMitigation(context.Context, string, string) (bool, string, error) {
	return g.mok, "mitigation gate", nil
}

func TestGateMitigation(t *testing.T) {
	mk := func() *contract.Diagnosis {
		return &contract.Diagnosis{By: "ai", Mitigation: &contract.Mitigation{Fix: contract.FixSpec{Plugin: "gitops", Op: "scale-out"}}}
	}
	d := mk()
	GateMitigation(context.Background(), gateStub{mok: false}, d)
	if !d.Mitigation.ReportOnly || d.Mitigation.Reason != "mitigation gate" {
		t.Fatalf("%+v", d.Mitigation)
	}
	d = mk()
	GateMitigation(context.Background(), gateStub{mok: true}, d)
	if d.Mitigation.ReportOnly {
		t.Fatalf("%+v", d.Mitigation)
	}
	d = mk()
	GateMitigation(context.Background(), nil, d)
	if !d.Mitigation.ReportOnly {
		t.Fatal("nil gate allowed a mitigation")
	}
}
