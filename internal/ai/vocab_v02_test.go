package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
)

// Off: the prompt is systemPrompt byte for byte (the golden file checks systemPrompt itself); on: admission, the
// constraint-object rule and culprit_object are in it, and nothing else of the off prompt is lost.
func TestPromptVocab(t *testing.T) {
	off := systemPrompt(10, 16, []string{"bundle"}, nil)
	if got := systemPromptIn(decide.VocabV1, 10, 16, []string{"bundle"}, nil); got != off {
		t.Fatal("VocabV1 prompt differs from the prompt as it was")
	}
	for _, s := range []string{"admission", "culprit_object", "constraint object"} {
		if strings.Contains(off, s) {
			t.Errorf("off prompt mentions %q", s)
		}
	}
	on := systemPromptIn(decide.VocabV02, 10, 16, []string{"bundle"}, nil)
	for _, s := range []string{
		`"culprit_object":"<Kind>/<namespace>/<name> or empty",`,
		"    admission       an admission webhook",
		"never stray_object",
		`"exceeded quota") → scheduling`,
		"ValidatingAdmissionPolicy/-/require-cost-center-label",
	} {
		if !strings.Contains(on, s) {
			t.Errorf("on prompt lacks %q", s)
		}
	}
	// every off line is still there except the conclusion line and the stray_object line
	onLines := map[string]bool{}
	for _, l := range strings.Split(on, "\n") {
		onLines[l] = true
	}
	for _, l := range strings.Split(off, "\n") {
		if !onLines[l] && !strings.Contains(l, `"conclusion":{`) && !strings.HasPrefix(strings.TrimSpace(l), "stray_object") {
			t.Errorf("on prompt lost the line %q", l)
		}
	}
}

func TestCulpritObjectForm(t *testing.T) {
	for in, want := range map[string]string{
		"Deployment/shop/worker":                      "Deployment/shop/worker",
		" ValidatingAdmissionPolicy/-/require-label ": "ValidatingAdmissionPolicy/-/require-label",
		"NetworkPolicy/shop/web-egress":               "NetworkPolicy/shop/web-egress",
		"Deployment/worker":                           "",
		"shop/Deployment/worker":                      "",
		"Deployment/shop/worker/x":                    "",
		"Deployment//worker":                          "",
		"Deployment/shop/<name>":                      "",
		"Deployment/shop/a b":                         "",
	} {
		got, ok := CulpritObject(in)
		if got != want || ok != (want != "") {
			t.Errorf("%q: %q %v", in, got, ok)
		}
	}
}

// culprit_object and where admission end to end: off, a reply that carries them is read as before (admission dropped
// for the category's where, no culprit_object); on, both are kept; a malformed object is left empty and recorded.
func TestVocabConclusion(t *testing.T) {
	reply := func(where, culprit string) string {
		return strings.Replace(concludeLeak, `"category":"memory_leak",`,
			`"category":"memory_leak","where":"`+where+`","culprit_object":"`+culprit+`",`, 1)
	}
	runV := func(v decide.Vocab, r string) *Run {
		d, s := newDiag(t, "INC-1999.json", scripted(r))
		d.Vocab = v
		run, err := d.Run(context.Background(), s)
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	off := runV(decide.VocabV1, reply("admission", "Deployment/shop/api"))
	base := runV(decide.VocabV1, strings.Replace(concludeLeak, `"category":"memory_leak",`, `"category":"memory_leak","where":"admission",`, 1))
	if c := off.Diagnosis.Conclusion; c == nil || c.Where != "code" || c.CulpritObject != "" {
		t.Fatalf("off: %+v", c)
	}
	a, _ := json.Marshal(off.Diagnosis.Conclusion)
	b, _ := json.Marshal(base.Diagnosis.Conclusion)
	if string(a) != string(b) || strings.Contains(string(a), "culprit") {
		t.Errorf("off: a culprit_object in the reply changed the conclusion:\n%s\n%s", a, b)
	}
	on := runV(decide.VocabV02, reply("admission", "ValidatingAdmissionPolicy/-/require-label"))
	if c := on.Diagnosis.Conclusion; c == nil || c.Where != "admission" || c.CulpritObject != "ValidatingAdmissionPolicy/-/require-label" {
		t.Fatalf("on: %+v", c)
	}
	if !on.Diagnosis.ReportOnly || on.Diagnosis.Fix != nil {
		t.Errorf("admission is reported: %+v", on.Diagnosis)
	}
	j, _ := json.Marshal(on.Diagnosis)
	var back contract.Diagnosis
	if err := json.Unmarshal(j, &back); err != nil || back.Conclusion.CulpritObject != "ValidatingAdmissionPolicy/-/require-label" {
		t.Errorf("round trip: %v %+v", err, back.Conclusion)
	}
	bad := runV(decide.VocabV02, reply("code", "the api deployment"))
	if c := bad.Diagnosis.Conclusion; c == nil || c.CulpritObject != "" || len(bad.Repairs) != 1 || !strings.Contains(bad.Repairs[0], "culprit_object") {
		t.Errorf("malformed: %+v %v", c, bad.Repairs)
	}
	empty := runV(decide.VocabV02, reply("code", ""))
	if c := empty.Diagnosis.Conclusion; c == nil || c.CulpritObject != "" || len(empty.Repairs) != 0 {
		t.Errorf("empty: %+v %v", c, empty.Repairs)
	}
}

// v0.3: the v0.2 prompt plus the node_component line in the where list and its rules after v0.2's; v0.2 and off
// never mention it.
func TestPromptVocabV03(t *testing.T) {
	off := systemPrompt(10, 16, []string{"bundle"}, nil)
	v2 := systemPromptIn(decide.VocabV02, 10, 16, []string{"bundle"}, nil)
	v3 := systemPromptIn(decide.VocabV03, 10, 16, []string{"bundle"}, nil)
	for _, p := range []string{off, v2} {
		if strings.Contains(p, "node_component") {
			t.Error("off / v0.2 prompt mentions node_component")
		}
	}
	line := "    node_component  " + decide.VocabV03.Desc(decide.NodeComponent) + "\n"
	for _, s := range []string{line, vocabV03Rules, "Node/-/<node>", "FailedScheduling: taints", "→ startup_config", "→ dependency"} {
		if !strings.Contains(v3, s) {
			t.Errorf("v0.3 prompt lacks %q", s)
		}
	}
	if back := strings.Replace(strings.Replace(v3, line, "", 1), vocabV03Rules, "", 1); back != v2 {
		t.Error("v0.3 prompt is not the v0.2 prompt plus node_component")
	}
}

// node_component end to end: v0.3 keeps it and a Node culprit_object, and reports; v0.2 drops it for the category's
// where, exactly as a reply without it.
func TestVocabV03Conclusion(t *testing.T) {
	reply := func(where, culprit string) string {
		return strings.Replace(concludeLeak, `"category":"memory_leak",`,
			`"category":"memory_leak","where":"`+where+`","culprit_object":"`+culprit+`",`, 1)
	}
	runV := func(v decide.Vocab, r string) *Run {
		d, s := newDiag(t, "INC-1999.json", scripted(r))
		d.Vocab = v
		run, err := d.Run(context.Background(), s)
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	on := runV(decide.VocabV03, reply("node_component", "Node/-/worker-1"))
	if c := on.Diagnosis.Conclusion; c == nil || c.Where != "node_component" || c.CulpritObject != "Node/-/worker-1" {
		t.Fatalf("v0.3: %+v", c)
	}
	if !on.Diagnosis.ReportOnly || on.Diagnosis.Fix != nil {
		t.Errorf("node_component is reported: %+v", on.Diagnosis)
	}
	pod := runV(decide.VocabV03, reply("node_component", "Pod/kube-system/kube-proxy-x7k2p"))
	if c := pod.Diagnosis.Conclusion; c == nil || c.CulpritObject != "Pod/kube-system/kube-proxy-x7k2p" {
		t.Errorf("component pod: %+v", c)
	}
	v2 := runV(decide.VocabV02, reply("node_component", "Node/-/worker-1"))
	base := runV(decide.VocabV02, reply("code", "Node/-/worker-1"))
	a, _ := json.Marshal(v2.Diagnosis.Conclusion)
	b, _ := json.Marshal(base.Diagnosis.Conclusion)
	if c := v2.Diagnosis.Conclusion; c == nil || c.Where != "code" || string(a) != string(b) {
		t.Errorf("v0.2 kept node_component:\n%s\n%s", a, b)
	}
}

// v0.4 = the v0.3 prompt plus the startup_config / runtime_config boundary: its two place lines and its rule; v1, v0.2
// and v0.3 do not have them.
func TestPromptVocabV04(t *testing.T) {
	off := systemPrompt(10, 16, []string{"bundle"}, nil)
	v2 := systemPromptIn(decide.VocabV02, 10, 16, []string{"bundle"}, nil)
	v3 := systemPromptIn(decide.VocabV03, 10, 16, []string{"bundle"}, nil)
	v4 := systemPromptIn(decide.VocabV04, 10, 16, []string{"bundle"}, nil)
	for _, p := range []string{off, v2, v3} {
		if strings.Contains(p, "startup_config vs runtime_config") || strings.Contains(p, "a new pod with this configuration") {
			t.Error("v1 / v0.2 / v0.3 prompt has the v0.4 boundary")
		}
	}
	line := func(v decide.Vocab, w decide.Where) string { return fmt.Sprintf("    %-15s %s\n", w, v.Desc(w)) }
	for _, s := range []string{vocabV04Rules, vocabV03Rules, line(decide.VocabV04, decide.StartupConfig), line(decide.VocabV04, decide.RuntimeConfig),
		"→ startup_config", "→ runtime_config", "node_component"} {
		if !strings.Contains(v4, s) {
			t.Errorf("v0.4 prompt lacks %q", s)
		}
	}
	back := strings.Replace(v4, vocabV04Rules, "", 1)
	for _, w := range []decide.Where{decide.StartupConfig, decide.RuntimeConfig} {
		back = strings.Replace(back, line(decide.VocabV04, w), line(decide.VocabV03, w), 1)
	}
	if back != v3 {
		t.Error("v0.4 prompt is not the v0.3 prompt plus the startup_config / runtime_config boundary")
	}
	for _, w := range decide.VocabV03.Wheres() {
		if !decide.VocabV04.ValidWhere(string(w)) {
			t.Errorf("v0.4 lacks the place %s", w)
		}
	}
	if len(decide.VocabV04.Wheres()) != len(decide.VocabV03.Wheres()) {
		t.Error("v0.4 changes the places")
	}
}
