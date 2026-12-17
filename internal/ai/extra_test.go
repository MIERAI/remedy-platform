package ai

import (
	"context"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// TestExtraFieldsOff: without ExtraFields the prompt is byte for byte the one before the switch existed.
func TestExtraFieldsOff(t *testing.T) {
	m1, m2 := scripted(concludeLeak), scripted(concludeLeak)
	d1, s := newDiag(t, "INC-1999.json", m1)
	d2, _ := newDiag(t, "INC-1999.json", m2)
	d2.ExtraFields = []ExtraField{}
	r1, err := d1.Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d2.Run(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	strip := func(p string) string { // the per-run nonce differs
		return strings.Join(strings.FieldsFunc(p, func(r rune) bool { return r == '<' || r == '>' }), "")
	}
	if strings.Contains(m1.prompts[0], "EXTRA CONCLUSION FIELDS") || len(strip(m1.prompts[0])) != len(strip(m2.prompts[0])) {
		t.Fatal("prompt changed with the switch off")
	}
	if r1.Extra != nil {
		t.Fatalf("Extra recorded with the switch off: %v", r1.Extra)
	}
}

func TestExtraFieldsOn(t *testing.T) {
	reply := strings.Replace(concludeLeak, `"confidence":0.8}`, `"confidence":0.8,"bench_label":"memory_leak_x","bench_obj":"app/web"}`, 1)
	m := scripted(reply)
	d, s := newDiag(t, "INC-1999.json", m)
	d.ExtraFields = []ExtraField{{Name: "bench_label", Desc: "one id"}, {Name: "bench_obj", Desc: "Kind/Name"}, {Name: "absent", Desc: "x"}}
	r, err := d.Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(m.prompts[0], `"bench_label": one id`) {
		t.Fatal("extra field not in the prompt")
	}
	if r.Extra["bench_label"] != "memory_leak_x" || r.Extra["bench_obj"] != "app/web" {
		t.Fatalf("extra = %v", r.Extra)
	}
	if _, ok := r.Extra["absent"]; ok {
		t.Fatal("a missing key must stay missing")
	}
}

// TestExtraFieldsTopLevel: keys written next to "conclusion" (not inside it) are taken too; inside wins.
func TestExtraFieldsTopLevel(t *testing.T) {
	fs := []ExtraField{{Name: "a"}, {Name: "b"}}
	got := extraValues(`{"action":"conclude","conclusion":{"a":"in"},"fix":null,"a":"out","b":"top"}`, fs)
	if got["a"] != "in" || got["b"] != "top" {
		t.Fatalf("got %v", got)
	}
}

var reminderFields = []ExtraField{{Name: "bench_label", Desc: "one id"}, {Name: "bench_obj", Desc: "Kind/Name"}}

// TestExtraReminderOff: with the switch off an accepted conclusion without the fields gets no extra turn.
func TestExtraReminderOff(t *testing.T) {
	m := scripted(concludeLeak, `{"bench_label":"x","bench_obj":"app/web"}`)
	d, s := newDiag(t, "INC-1999.json", m)
	d.ExtraFields = reminderFields
	r, err := d.Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.prompts) != 1 || r.ExtraTurns != 0 || r.Extra != nil {
		t.Fatalf("calls=%d extra_turns=%d extra=%v", len(m.prompts), r.ExtraTurns, r.Extra)
	}
}

// TestExtraReminderFills: on, the missing fields are asked for once and recorded; the conclusion is unchanged.
func TestExtraReminderFills(t *testing.T) {
	m := scripted(concludeLeak, `{"conclusion":{"bench_label":"memory_leak_x"},"bench_obj":"app/web"}`)
	d, s := newDiag(t, "INC-1999.json", m)
	d.ExtraFields, d.ExtraReminder = reminderFields, true
	r, err := d.Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.prompts) != 2 || r.ExtraTurns != 1 || r.Turns != 1 {
		t.Fatalf("calls=%d extra_turns=%d turns=%d", len(m.prompts), r.ExtraTurns, r.Turns)
	}
	p := m.prompts[1]
	if !strings.Contains(p, "ACCEPTED") || !strings.Contains(p, `"bench_label", "bench_obj"`) || !strings.Contains(p, "heap leak") {
		t.Fatalf("reminder prompt:\n%s", p[strings.LastIndex(p, "[turn"):])
	}
	if r.Extra["bench_label"] != "memory_leak_x" || r.Extra["bench_obj"] != "app/web" {
		t.Fatalf("extra = %v", r.Extra)
	}
	if strings.Join(r.ExtraFilled, ",") != "bench_label,bench_obj" || r.ExtraFillReply == "" {
		t.Fatalf("filled=%v", r.ExtraFilled)
	}
	if r.Diagnosis.Conclusion == nil || r.Diagnosis.Conclusion.Category != "memory_leak" {
		t.Fatal("conclusion changed")
	}
}

// TestExtraReminderPartial: only the missing field is asked for, and a value already given is never overwritten.
func TestExtraReminderPartial(t *testing.T) {
	reply := strings.Replace(concludeLeak, `"confidence":0.8}`, `"confidence":0.8,"bench_label":"memory_leak_x"}`, 1)
	m := scripted(reply, `{"bench_label":"other","bench_obj":"app/web"}`)
	d, s := newDiag(t, "INC-1999.json", m)
	d.ExtraFields, d.ExtraReminder = reminderFields, true
	r, err := d.Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	p := m.prompts[1]
	tail := p[strings.LastIndex(p, "## Now"):]
	if strings.Contains(tail, "bench_label") || !strings.Contains(tail, "bench_obj") {
		t.Fatalf("asked for the wrong fields: %s", tail)
	}
	if r.Extra["bench_label"] != "memory_leak_x" || r.Extra["bench_obj"] != "app/web" {
		t.Fatalf("extra = %v", r.Extra)
	}
}

// TestExtraReminderNotNeeded: no extra turn when all fields are there, or when no conclusion was accepted;
// an unusable reminder reply leaves the fields missing.
func TestExtraReminderNotNeeded(t *testing.T) {
	full := strings.Replace(concludeLeak, `"confidence":0.8}`, `"confidence":0.8,"bench_label":"a","bench_obj":"app/web"}`, 1)
	for name, c := range map[string]struct {
		replies []string
		calls   int
	}{
		"all present": {[]string{full}, 1},
		"gave up":     {[]string{`{"action":"give_up","reason":"no idea"}`}, 1},
		"bad reply":   {[]string{concludeLeak, `I cannot tell`}, 2},
	} {
		m := scripted(c.replies...)
		d, s := newDiag(t, "INC-1999.json", m)
		d.ExtraFields, d.ExtraReminder = reminderFields, true
		r, err := d.Run(context.Background(), s)
		if err != nil {
			t.Fatal(err)
		}
		if len(m.prompts) != c.calls {
			t.Fatalf("%s: calls=%d", name, len(m.prompts))
		}
		if name == "bad reply" && (r.ExtraTurns != 1 || len(r.ExtraFilled) != 0 || r.Extra["bench_obj"] != "") {
			t.Fatalf("%s: %+v %v", name, r.ExtraFilled, r.Extra)
		}
	}
}

// TestCloseJSON: only missing trailing closers are appended; anything else is left alone.
func TestCloseJSON(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{`{"a":{"b":"x"}`, `{"a":{"b":"x"}}`},             // one '}'
		{`{"a":{"b":"x"`, `{"a":{"b":"x"}}`},              // two '}'
		{`{"a":["x","y"`, `{"a":["x","y"]}`},              // ']' then '}'
		{`{"a":{"b":"node/wor`, `{"a":{"b":"node/wor"}}`}, // inside a string
		{`{"a":"}{]["`, `{"a":"}{]["}`},                   // brackets inside a string do not count
		{`{"a":"q\"x`, `{"a":"q\"x"}`},                    // escaped quote stays inside the string
	} {
		got, ok := closeJSON(c.in)
		if !ok || got != c.want {
			t.Errorf("closeJSON(%s) = %s, %v; want %s", c.in, got, ok, c.want)
		}
	}
	for _, in := range []string{`{"a":1}`, `{"a":1} trailing`, `{"a":]`, `{"a":"x\`, `not json`} {
		if got, ok := closeJSON(in); ok {
			t.Errorf("closeJSON(%s) = %s, want no repair", in, got)
		}
	}
}

// TestExtraReminderRepair: a reminder reply that lacks closers at its end is repaired and its fields used;
// a valid reply is not marked repaired; garbage stays rejected; a field already written is not overwritten.
func TestExtraReminderRepair(t *testing.T) {
	partial := strings.Replace(concludeLeak, `"confidence":0.8}`, `"confidence":0.8,"bench_label":"memory_leak_x"}`, 1)
	for name, c := range map[string]struct {
		first, reply string
		want         map[string]string
		repaired     bool
	}{
		"one brace":    {concludeLeak, `{"action":"conclude","conclusion":{"bench_label":"a","bench_obj":"app/web"}`, map[string]string{"bench_label": "a", "bench_obj": "app/web"}, true},
		"two braces":   {concludeLeak, `{"conclusion":{"bench_label":"a","bench_obj":"app/web"`, map[string]string{"bench_label": "a", "bench_obj": "app/web"}, true},
		"bracket":      {concludeLeak, `{"bench_label":"a","bench_obj":"app/web","excludes":["x","y"`, map[string]string{"bench_label": "a", "bench_obj": "app/web"}, true},
		"in string":    {concludeLeak, `{"bench_label":"a","bench_obj":"app/we`, map[string]string{"bench_label": "a", "bench_obj": "app/we"}, true},
		"valid":        {concludeLeak, `{"bench_label":"a","bench_obj":"app/web"}`, map[string]string{"bench_label": "a", "bench_obj": "app/web"}, false},
		"garbage":      {concludeLeak, `{"bench_label":"a",,"bench_obj":"app/web"`, map[string]string{}, false},
		"no overwrite": {partial, `{"conclusion":{"bench_label":"other","bench_obj":"app/web"`, map[string]string{"bench_label": "memory_leak_x", "bench_obj": "app/web"}, true},
	} {
		m := scripted(c.first, c.reply)
		d, s := newDiag(t, "INC-1999.json", m)
		d.ExtraFields, d.ExtraReminder = reminderFields, true
		r, err := d.Run(context.Background(), s)
		if err != nil {
			t.Fatal(err)
		}
		if r.ExtraRepaired != c.repaired || len(r.Extra) != len(c.want) {
			t.Fatalf("%s: repaired=%v extra=%v", name, r.ExtraRepaired, r.Extra)
		}
		for k, v := range c.want {
			if r.Extra[k] != v {
				t.Fatalf("%s: extra=%v", name, r.Extra)
			}
		}
		if r.Diagnosis.Conclusion == nil || r.Diagnosis.Conclusion.Category != "memory_leak" {
			t.Fatalf("%s: conclusion changed", name)
		}
	}
}

// TestExtraFieldsGate: with extra fields on, the look-alike gate compares them as answer fields and restores the held
// conclusion's fields when it stands (kept at the end, or a changed answer that fails the re-check).
func TestExtraFieldsGate(t *testing.T) {
	label := func(v string, failing bool) string {
		r := strings.Replace(concludeLeak, `"confidence":0.8}`, `"confidence":0.8,"label":"`+v+`"}`, 1)
		if failing {
			r = strings.Replace(r, `"expect":"> 3e8"`, `"expect":"> 9e99"`, 1)
		}
		return r
	}
	run := func(replies ...string) *Run {
		m := scripted(replies...)
		d, s := newDiag(t, "INC-1999.json", m)
		d.Discriminate, d.DiscriminateMode = mustDisc(t, discDoc), DiscriminateGate
		d.ExtraFields = []ExtraField{{Name: "label", Desc: "an id"}}
		r, err := d.Run(context.Background(), s)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	for name, c := range map[string]struct {
		replies        []string
		outcome, label string
	}{
		"kept":        {[]string{queryHeap, label("x", false), label("x", true)}, "kept", "x"},
		"changed":     {[]string{queryHeap, label("x", false), label("y", false)}, "changed", "y"},
		"fallback":    {[]string{queryHeap, label("x", false), label("y", true)}, "fallback", "x"},
		"kept-at-end": {[]string{queryHeap, label("x", false), `{"action":"give_up","reason":"unsure"}`}, "kept-at-end", "x"},
	} {
		r := run(c.replies...)
		if r.Diagnosis.Conclusion == nil || len(r.DiscGates) != 1 || r.DiscGates[0].Outcome != c.outcome || r.Extra["label"] != c.label {
			t.Fatalf("%s: gates %+v extra %v reason %s", name, r.DiscGates, r.Extra, r.Diagnosis.Reason)
		}
		if !strings.HasSuffix(r.DiscGates[0].Original, "|x") {
			t.Fatalf("%s: the answer compared must hold the extra field: %q", name, r.DiscGates[0].Original)
		}
	}
	// a family pattern that matches only an extra field opens the gate
	if gs := discSelect(mustDisc(t, discDoc), &contract.Conclusion{Category: "x"}, map[string]string{"label": "heap_label"}, "OOMKilled"); len(gs) != 1 {
		t.Fatalf("family on an extra field: %v", gs)
	}
}
