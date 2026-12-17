package ai

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// discDoc: the heap group fires on a memory_leak conclusion once OOMKilled was seen (queryHeap shows it).
const discDoc = `version: 1
never: ['cosmic']
groups:
  - name: heap
    family: ['memory_leak', 'heap_label']
    signals: ['OOMKilled']
    read: read the heap trend
    items:
      - before: a heap leak
        rule_out: a limit that is too low
        check: the heap must grow over the window
  - name: other
    family: ['disk']
    signals: ['.']
    items:
      - {before: a full disk, rule_out: log volume, check: look at the volume}
`

func mustDisc(t *testing.T, s string) *Discrimination {
	t.Helper()
	d, err := ParseDiscrimination([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func gateDiag(t *testing.T, doc string, replies ...string) (*Run, *fakeModel) {
	t.Helper()
	m := scripted(replies...)
	d, s := newDiag(t, "INC-1999.json", m)
	d.Discriminate = mustDisc(t, doc)
	d.DiscriminateMode = DiscriminateGate
	r, err := d.Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	return r, m
}

// withLabel: concludeLeak with the answer field where set to label (the answer the gate compares); failing: one claim
// that cannot hold.
func withLabel(label string, failing bool) string {
	r := strings.Replace(concludeLeak, `"confidence":0.8}`, `"confidence":0.8,"where":"`+label+`"}`, 1)
	if failing {
		r = strings.Replace(r, `"expect":"> 3e8"`, `"expect":"> 9e99"`, 1)
	}
	return r
}

// TestDiscriminateOff: nil = the prompt and the run are as before.
func TestDiscriminateOff(t *testing.T) {
	m := scripted(queryHeap, concludeLeak)
	d, s := newDiag(t, "INC-1999.json", m)
	r, err := d.Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(m.prompts[0], "LOOK-ALIKE") || r.DiscGates != nil || r.Diagnosis.Conclusion == nil || r.Turns != 2 {
		t.Fatalf("switch off changed the run: turns %d gates %v", r.Turns, r.DiscGates)
	}
}

func TestDiscriminatePrompt(t *testing.T) {
	m := scripted(queryHeap, concludeLeak)
	d, s := newDiag(t, "INC-1999.json", m)
	d.Discriminate = mustDisc(t, discDoc)
	r, err := d.Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(m.prompts[0], "LOOK-ALIKE FAULTS") || !strings.Contains(m.prompts[0], "Before concluding a heap leak, rule out a limit that is too low: the heap must grow over the window") {
		t.Fatalf("checklist not in the system prompt")
	}
	if r.DiscGates != nil || r.Turns != 2 {
		t.Fatal("prompt mode must not add a turn")
	}
}

// TestDiscriminateGateKept: same answer after the checklist → the accepted conclusion stands without a second re-check
// (the second reply's claim could not hold).
func TestDiscriminateGateKept(t *testing.T) {
	r, m := gateDiag(t, discDoc, queryHeap, withLabel("x", false), withLabel("x", true))
	if strings.Contains(m.prompts[0], "LOOK-ALIKE FAULTS") {
		t.Fatal("gate mode must not put the lists in the prompt")
	}
	if !strings.Contains(m.prompts[2], "look-alike faults") || !strings.Contains(m.prompts[2], "[heap]") || !strings.Contains(m.prompts[2], "every field including any extra conclusion fields") {
		t.Fatal("checklist not sent back")
	}
	if r.Diagnosis.Conclusion == nil || r.Turns != 3 || len(r.DiscGates) != 1 || r.DiscGates[0].Outcome != "kept" || len(r.DiscGates[0].Groups) != 1 {
		t.Fatalf("turns %d gates %+v conclusion %v reason %s", r.Turns, r.DiscGates, r.Diagnosis.Conclusion, r.Diagnosis.Reason)
	}
	if len(r.RecheckFailures) != 0 {
		t.Fatalf("kept answer was re-checked: %+v", r.RecheckFailures)
	}
}

// TestDiscriminateGateChanged: a new answer whose claims hold replaces the first.
func TestDiscriminateGateChanged(t *testing.T) {
	r, _ := gateDiag(t, discDoc, queryHeap, withLabel("x", false), withLabel("y", false))
	if r.Diagnosis.Conclusion == nil || r.DiscGates[0].Outcome != "changed" || !strings.Contains(r.DiscGates[0].Original, "|x|") {
		t.Fatalf("gates %+v", r.DiscGates)
	}
}

// TestDiscriminateGateFallback: a new answer that fails the re-check → the accepted conclusion stands, recorded.
func TestDiscriminateGateFallback(t *testing.T) {
	r, _ := gateDiag(t, discDoc, queryHeap, withLabel("x", false), withLabel("y", true))
	if r.Diagnosis.Conclusion == nil || r.DiscGates[0].Outcome != "fallback" || r.DiscGates[0].Original == "" {
		t.Fatalf("gates %+v reason %s", r.DiscGates, r.Diagnosis.Reason)
	}
	if len(r.RecheckFailures) == 0 {
		t.Fatal("the changed answer must have been re-checked (and failed)")
	}
	// an unknown category is a failed answer too
	unk := strings.Replace(withLabel("y", false), `"category":"memory_leak"`, `"category":"cosmic_rays"`, 1)
	r, _ = gateDiag(t, discDoc, queryHeap, withLabel("x", false), unk)
	if c := r.Diagnosis.Conclusion; c == nil || c.Category != "memory_leak" || r.DiscGates[0].Outcome != "fallback" {
		t.Fatalf("conclusion %+v gates %+v", c, r.DiscGates)
	}
}

// TestDiscriminateGateEnds: giving up or running out of turns after the checklist keeps the accepted conclusion.
func TestDiscriminateGateEnds(t *testing.T) {
	r, _ := gateDiag(t, discDoc, queryHeap, withLabel("x", false), `{"action":"give_up","reason":"unsure"}`)
	if r.Diagnosis.Conclusion == nil || r.DiscGates[0].Outcome != "kept-at-end" {
		t.Fatalf("give up: gates %+v reason %s", r.DiscGates, r.Diagnosis.Reason)
	}
	m := scripted(queryHeap, withLabel("x", false), queryHeap)
	d, s := newDiag(t, "INC-1999.json", m)
	d.MaxTurns = 3
	d.Discriminate = mustDisc(t, discDoc)
	d.DiscriminateMode = DiscriminateGate
	r, err := d.Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if r.Diagnosis.Conclusion == nil || r.DiscGates[0].Outcome != "kept-at-end" || len(r.Transcript) != 3 {
		t.Fatalf("turns used up: gates %+v transcript %d reason %s", r.DiscGates, len(r.Transcript), r.Diagnosis.Reason)
	}
}

// TestDiscriminateGateNoTurnLeft: on the last turn the conclusion stands.
func TestDiscriminateGateNoTurnLeft(t *testing.T) {
	m := scripted(queryHeap, concludeLeak)
	d, s := newDiag(t, "INC-1999.json", m)
	d.MaxTurns = 2
	d.Discriminate = mustDisc(t, discDoc)
	d.DiscriminateMode = DiscriminateBoth
	r, err := d.Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if r.Diagnosis.Conclusion == nil || r.DiscGates != nil {
		t.Fatalf("gates %v", r.DiscGates)
	}
}

// TestDiscriminateGateNeedsFamilyAndSignal: no family match, no signal in the evidence, or a never pattern → no gate.
func TestDiscriminateGateNeedsFamilyAndSignal(t *testing.T) {
	for name, doc := range map[string]string{
		"family": strings.Replace(discDoc, "['memory_leak', 'heap_label']", "['nothing-like-this']", 1),
		"signal": strings.Replace(discDoc, "['OOMKilled']", "['FailedScheduling']", 1),
		"never":  strings.Replace(discDoc, "never: ['cosmic']", "never: ['leak']", 1),
	} {
		r, _ := gateDiag(t, doc, queryHeap, withLabel("x", false))
		if r.Diagnosis.Conclusion == nil || r.DiscGates != nil || r.Turns != 2 {
			t.Errorf("%s: turns %d gates %v", name, r.Turns, r.DiscGates)
		}
	}
	// the family is read from the answer fields, not from the free-text cause
	r, _ := gateDiag(t, strings.Replace(discDoc, "['memory_leak', 'heap_label']", "['heap leak']", 1), queryHeap, withLabel("x", false))
	if r.DiscGates != nil {
		t.Fatal("family matched the cause text")
	}
}

func TestParseDiscriminationErrors(t *testing.T) {
	for name, doc := range map[string]string{
		"version":  strings.Replace(discDoc, "version: 1", "version: 2", 1),
		"regex":    strings.Replace(discDoc, "['disk']", "['(']", 1),
		"never":    strings.Replace(discDoc, "['cosmic']", "['(']", 1),
		"unknown":  discDoc + "extra: 1\n",
		"item":     strings.Replace(discDoc, "rule_out: log volume, ", "", 1),
		"repeated": strings.Replace(discDoc, "name: other", "name: heap", 1),
		"signals":  strings.Replace(discDoc, "    signals: ['.']\n", "", 1),
	} {
		if _, err := ParseDiscrimination([]byte(doc)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// TestShippedChecklist: the checklist in eval/ loads, fires only on its own families with their signals, never on
// code / runtime / performance answers, and names no concrete environment (only Kubernetes vocabulary).
func TestShippedChecklist(t *testing.T) {
	d, err := LoadDiscrimination("../../eval/discriminate/k8s-lookalike.yaml")
	if err != nil {
		t.Fatal(err)
	}
	pull := `Warning Failed kubelet Failed to pull image "r.example/x:1": lookup r.example: no such host`
	sched := `Warning FailedScheduling 0/4 nodes are available: 2 node(s) were unschedulable`
	quota := `Error creating: pods "x-" is forbidden: exceeded quota: q, requested: pods=1`
	all := pull + "\n" + sched + "\n" + quota
	for _, c := range []struct {
		where, label, evidence, want string
	}{
		{"image", "incorrect_image_reference", pull, "image-pull"},
		{"image", "incorrect_image_reference", sched, ""}, // family without its signals
		{"scheduling", "node_selector_mismatch", sched, "scheduling"},
		{"resources", "memory_capacity_mismatch", sched, "scheduling"},
		{"scheduling", "namespace_cpu_quota_exceeded", quota, "admission-quota"},
		{"network", "service_selector_mismatch", `Error from server (NotFound): services "a" not found`, "admission-quota"},
		{"network", "service_selector_mismatch", "endpoints a <none>", ""},
		// never: code, runtime, performance answers, whatever the evidence shows
		{"code", "code_wrong_return", all, ""},
		{"resources", "pod_cpu_overload", all, ""},
		{"resources", "container_memory_limit_too_low", all, ""},
		{"probe", "liveness_probe_incorrect_port", all, ""},
		{"network", "pod_network_delay", all, ""},
		{"dependency", "", all, ""},
	} {
		gs := discSelect(d, &contract.Conclusion{Cause: "x", Category: c.label, Where: c.where}, nil, c.evidence)
		names := []string{}
		for _, g := range gs {
			names = append(names, g.Name)
		}
		got := strings.Join(names, ",")
		if c.want == "" && got != "" || c.want != "" && !strings.Contains(got, c.want) {
			t.Errorf("%s/%s -> %q, want %q", c.where, c.label, got, c.want)
		}
	}
	p := discPrompt(d, "")
	bad := regexp.MustCompile(`(?i)boutique|frontend|cartservice|checkout|payment|redis|ghcr|docker\.io|pkg\.dev|worker-\d|\bcase\b|scheduling/\d`)
	if m := bad.FindString(p); m != "" {
		t.Fatalf("checklist names something concrete: %q", m)
	}
}
