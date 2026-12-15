package knowledge

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/diffdx"
	"github.com/MIERAI/remedy-platform/internal/rule"
)

const ruleBody = `schema: rule/v1
id: r-one
category: config_drift
when: {symptom: [custom], target_kind: [k8s-workload]}
evidence:
  - {name: x, source: literal, query: '1'}
match: x == 1
cause: c
layer: L0
`

func ruleEnvelope(id, status string) string {
	return "knowledge:\n  schema: knowledge/v1\n  id: " + id + "\n  kind: rule\n  version: 2\n  status: " + status +
		"\n  provenance: {by: cases, ref: 'PR 9'}\n  owner: team-a\n  screening: {}\n  history: []\n"
}

func TestRuleEnvelope(t *testing.T) {
	rs, err := rule.Parse([]byte(ruleEnvelope("r-one", "shadow")+ruleBody), "r.yaml")
	if err != nil {
		t.Fatal(err)
	}
	set, _ := rule.NewSet(rs)
	e := FromRules(set)[0]
	if e.ID != "r-one" || e.Version != 2 || e.Status != StatusShadow || e.Provenance != (Provenance{By: ByCases, Ref: "PR 9"}) ||
		e.Owner != "team-a" || e.Family != "config_drift" {
		t.Fatalf("%+v", e)
	}
	// Without an envelope: active, version 1, human, the file as the reference.
	rs, err = rule.Parse([]byte(ruleBody), "r.yaml")
	if err != nil {
		t.Fatal(err)
	}
	set, _ = rule.NewSet(rs)
	if e := FromRules(set)[0]; e.Version != 1 || e.Status != StatusActive || e.Provenance != (Provenance{By: ByHuman, Ref: "r.yaml"}) || e.Owner != "" {
		t.Fatalf("no envelope: %+v", e)
	}
	for name, bad := range map[string]string{
		"other id":     ruleEnvelope("r-two", "active"),
		"bad status":   ruleEnvelope("r-one", "retired"),
		"unknown key":  ruleEnvelope("r-one", "active") + "  extra: 1\n",
		"wrong kind":   strings.Replace(ruleEnvelope("r-one", "active"), "kind: rule", "kind: tree", 1),
		"wrong schema": strings.Replace(ruleEnvelope("r-one", "active"), "knowledge/v1", "knowledge/v2", 1),
	} {
		if _, err := rule.Parse([]byte(bad+ruleBody), "r.yaml"); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestTreeAndChecklistEnvelopes(t *testing.T) {
	raw, err := os.ReadFile("../diffdx/trees/image.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := diffdx.Parse([]byte(strings.Replace(string(raw), "id: diffdx:image", "id: diffdx:other", 1))); err == nil {
		t.Fatal("tree envelope with another id accepted")
	}
	shadow := strings.Replace(string(raw), "status: active", "status: shadow", 1)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "image.yaml"), []byte(shadow), 0o644); err != nil {
		t.Fatal(err)
	}
	ts, err := diffdx.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if e := FromTrees(ts)[0]; e.ID != "diffdx:image" || e.Status != StatusShadow || e.Owner != "maintainers" {
		t.Fatalf("%+v", e)
	}

	b, err := os.ReadFile("../../eval/discriminate/k8s-lookalike.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for name, bad := range map[string]string{
		"unknown group": strings.Replace(string(b), "id: lookalike:image-pull", "id: lookalike:nothing", 1),
		"repeated":      strings.Replace(string(b), "id: lookalike:scheduling", "id: lookalike:image-pull", 1),
	} {
		if _, err := ai.ParseDiscrimination([]byte(bad)); err == nil {
			t.Errorf("checklist %s accepted", name)
		}
	}
}

// The repository's files carry envelopes that say what the implicit one says (active, v1, human), plus the owner; the
// parsed bodies are the same as without them.
func TestRepositoryEnvelopes(t *testing.T) {
	set := load(t)
	for _, e := range set.Entries {
		if e.Owner != "maintainers" || e.Status != StatusActive || e.Version != 1 || e.Provenance.By != ByHuman || e.Provenance.Ref != e.Source {
			t.Errorf("%+v", e)
		}
	}
	strip := func(s string) string {
		var out []string
		in := false
		for _, l := range strings.SplitAfter(s, "\n") {
			if strings.HasPrefix(l, "knowledge:") {
				in = true
				continue
			}
			if in && strings.HasPrefix(l, " ") {
				continue
			}
			in = false
			out = append(out, l)
		}
		return strings.Join(out, "")
	}
	files, _ := filepath.Glob("../../rules/*.yaml")
	for _, f := range files {
		raw, _ := os.ReadFile(f)
		with, err := rule.Parse(raw, f)
		if err != nil {
			t.Fatal(err)
		}
		without, err := rule.Parse([]byte(strip(string(raw))), f)
		if err != nil || len(with) != len(without) {
			t.Fatalf("%s: %v", f, err)
		}
		for i := range with {
			if with[i].Knowledge == nil || without[i].Knowledge != nil {
				t.Fatalf("%s: envelope %v / %v", f, with[i].Knowledge, without[i].Knowledge)
			}
			a, b := with[i].Rule, without[i].Rule
			a.Knowledge = nil
			if !equalJSON(t, a, b) {
				t.Errorf("%s#%d: body differs with the envelope", f, i+1)
			}
		}
	}
}

func equalJSON(t *testing.T, a, b any) bool {
	t.Helper()
	ja, err1 := json.Marshal(a)
	jb, err2 := json.Marshal(b)
	if err1 != nil || err2 != nil {
		t.Fatal(err1, err2)
	}
	return string(ja) == string(jb)
}
