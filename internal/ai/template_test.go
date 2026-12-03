package ai

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

func TestBuildFixTemplates(t *testing.T) {
	probe := &contract.Conclusion{Category: "probe_misconfiguration", Layer: contract.L1Config}
	for _, tc := range []struct {
		c    *contract.Conclusion
		fix  string
		want string // "" = error
	}{
		{probe, `{"template":"set-probe","params":{"probe":"livenessProbe","path":"/healthz"}}`, `gitops/set-probe {"path":"/healthz","probe":"liveness"}`},
		{probe, `{"plugin":"gitops","op":"set-probe","fields":{"probe":"liveness","failure_threshold":6}}`, `gitops/set-probe {"failure_threshold":6,"probe":"liveness"}`},
		{probe, `{"template":"set-probe","params":{"probe":"liveness"}}`, ""},                      // nothing to change
		{probe, `{"template":"set-replicas","params":{"replicas":3}}`, ""},                         // not this category's template
		{probe, `{"template":"set-probe","params":{"probe":"liveness","path":"x; rm -rf /"}}`, ""}, // not a path
		{probe, `{"template":"set-probe","params":{"probe":"liveness","period_seconds":0}}`, ""},   // out of range
		{&contract.Conclusion{Category: "traffic_spike", Layer: contract.L1Config}, `{"template":"set-replicas","params":{"replicas":4}}`, `gitops/set-replicas value=4`},
		{&contract.Conclusion{Category: "cpu_saturation", Layer: contract.L1Config}, `{"template":"set-cpu","params":{"limits.cpu":"1"}}`, `gitops/set-resources {"limits.cpu":"1"}`},
		{&contract.Conclusion{Category: "cpu_saturation", Layer: contract.L1Config}, `{"template":"set-cpu","params":{"limits.memory":"1Gi"}}`, ""}, // memory is not a CPU template's
		{&contract.Conclusion{Category: "resource_limit_misconfiguration", Layer: contract.L1Config}, `{"template":"set-resources","params":{"limits.memory":"128Mi","container":"worker"}}`, `gitops/set-resources {"container":"worker","limits.memory":"128Mi"}`},
		{&contract.Conclusion{Category: "crash_loop_bad_config", Layer: contract.L1Config}, `{"template":"set-probe","params":{"probe":"liveness","path":"/"}}`, ""}, // no templates
		{probe, `null`, "<nil>"},
	} {
		f, err := FixFromReply(json.RawMessage(tc.fix), tc.c)
		got := "<nil>"
		if f != nil {
			fb, _ := json.Marshal(f.Fields)
			got = f.Plugin + "/" + f.Op + " " + string(fb)
			if f.Value != nil {
				got = f.Plugin + "/" + f.Op + " value=" + strings.TrimSuffix(strings.TrimSuffix(jsonStr(f.Value), ".0"), "")
			}
		}
		if tc.want == "" {
			if err == nil {
				t.Errorf("%s: accepted %s", tc.fix, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("%s: got %s (%v), want %s", tc.fix, got, err, tc.want)
		}
	}
}

func jsonStr(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestPlatformMitigationRollback(t *testing.T) {
	s := contract.Symptom{StartsAt: time.Now(), Target: contract.Target{Labels: map[string]string{
		contract.LabelChange: "image", contract.LabelChangeLead: "60", contract.LabelChangeContainer: "api",
		contract.LabelChangeTagFrom: "v1", contract.LabelChangeTagTo: "v2", contract.LabelChangeImageFrom: "x:v1", contract.LabelChangeImageTo: "x:v2"}}}
	m := PlatformMitigation(&contract.Conclusion{Category: "bad_deployment", Layer: contract.L3Code}, s)
	if m == nil || m.Fix.Op != "rollback" || m.Fix.Fields["to"] != "v1" {
		t.Fatalf("rollback mitigation: %+v", m)
	}
	if PlatformMitigation(&contract.Conclusion{Category: "cpu_saturation", Layer: contract.L1Config}, s) != nil {
		t.Error("no platform mitigation for cpu_saturation")
	}
	s.Target.Labels[contract.LabelChange] = "restart"
	if PlatformMitigation(&contract.Conclusion{Category: "bad_deployment", Layer: contract.L3Code}, s) != nil {
		t.Error("rollback without an image change")
	}
}

func TestSystemPromptHasTemplates(t *testing.T) {
	p := systemPrompt(10, 16, []string{"bundle"}, nil)
	if !strings.Contains(p, "FIX TEMPLATES") || !strings.Contains(p, "set-probe") {
		t.Fatal("no template section")
	}
	if strings.Contains(p, `{"plugin":"gitops","op":"set-replicas"`) {
		t.Error("gitops template ops must not be offered as raw ops")
	}
}

// TestFixTurn: an accepted conclusion of a template category without a fix gets one extra turn for the template.
func TestFixTurn(t *testing.T) {
	c := strings.Replace(concludeLeak, `"category":"memory_leak"`, `"category":"probe_misconfiguration"`, 1)
	c = strings.Replace(c, `"fix":{"plugin":"issue","op":"open-issue","fields":{"title":"heap leak","body":"heap grows 420MB in 1 minute"}}`, `"fix":null`, 1)
	r, err := run(t, "INC-1999.json", scripted(c, `{"fix":{"template":"set-probe","params":{"probe":"liveness","path":"/healthz"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if r.Diagnosis.Fix == nil || r.Diagnosis.Fix.Op != "set-probe" || r.FixTurns != 1 {
		t.Fatalf("fix turn: fix=%+v turns=%d reason=%s", r.Diagnosis.Fix, r.FixTurns, r.Diagnosis.Reason)
	}
	// a fix turn answered with null + reason: no fix, the reason kept
	r, _ = run(t, "INC-1999.json", scripted(c, `{"fix":null,"reason":"the probe is fine, the app is slow"}`))
	if r.Diagnosis.Fix != nil || !strings.Contains(r.Diagnosis.Reason, "app is slow") {
		t.Fatalf("null fix turn: %+v %s", r.Diagnosis.Fix, r.Diagnosis.Reason)
	}
}

func TestRestoreProbeTemplate(t *testing.T) {
	c := &contract.Conclusion{Category: "probe_misconfiguration", Layer: contract.L1Config}
	f, err := FixFromReply([]byte(`{"template":"restore-probe","params":{"probe":"readiness"}}`), c)
	if err != nil || f == nil || f.Op != "restore-probe" || f.Fields["probe"] != "readiness" {
		t.Fatalf("%+v %v", f, err)
	}
	if _, err := FixFromReply([]byte(`{"template":"restore-probe","params":{"probe":"readiness","path":"/x"}}`), c); err == nil {
		t.Fatal("restore-probe took a path")
	}
}
