package ai

import (
	"context"
	"encoding/json"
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
