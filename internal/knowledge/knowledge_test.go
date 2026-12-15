package knowledge

import (
	"os"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/diffdx"
	"github.com/MIERAI/remedy-platform/internal/rule"
)

func load(t *testing.T) *Set {
	t.Helper()
	rs, err := rule.LoadDir("../../rules")
	if err != nil {
		t.Fatal(err)
	}
	ts, err := diffdx.LoadBuiltin()
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile("../../eval/discriminate/k8s-lookalike.yaml")
	if err != nil {
		t.Fatal(err)
	}
	chk, err := ai.ParseDiscrimination(b)
	if err != nil {
		t.Fatal(err)
	}
	var all []Entry
	all = append(all, FromRules(rs)...)
	all = append(all, FromTrees(ts)...)
	all = append(all, FromChecklist(chk, "k8s-lookalike.yaml")...)
	set, err := NewSet(all)
	if err != nil {
		t.Fatal(err)
	}
	if len(rs.Rules) == 0 || len(ts.Trees) == 0 || len(chk.Groups) == 0 {
		t.Fatalf("nothing loaded: %d rules, %d trees, %d groups", len(rs.Rules), len(ts.Trees), len(chk.Groups))
	}
	c := set.Counts()
	if c[KindRule][StatusActive] != len(rs.Rules) || c[KindTree][StatusActive] != len(ts.Trees) ||
		c[KindChecklist][StatusActive] != len(chk.Groups) || len(set.Entries) != len(rs.Rules)+len(ts.Trees)+len(chk.Groups) {
		t.Fatalf("counts %v", c)
	}
	return set
}

// Every existing artifact is an active, version 1, human entry whose body is the artifact the platform evaluates.
func TestExistingArtifactsAreActiveHumanV1(t *testing.T) {
	set := load(t)
	for _, e := range set.Entries {
		if e.Status != StatusActive || e.Version != 1 || e.Provenance.By != ByHuman || e.Provenance.Ref != e.Source || e.Source == "" || e.Body == nil {
			t.Errorf("%+v", e)
		}
	}
	r, ok := set.Get("drift-resync")
	if !ok || r.Kind != KindRule || r.Family != "config_drift" || r.Body.(*rule.Compiled).ID != "drift-resync" {
		t.Fatalf("drift-resync: %+v %v", r, ok)
	}
	tr, ok := set.Get(diffdx.RulePrefix + "admission")
	if !ok || tr.Kind != KindTree || tr.Family != "admission" || tr.Source != "builtin:admission.yaml" {
		t.Fatalf("tree: %+v %v", tr, ok)
	}
	g, ok := set.Get("lookalike:image-pull")
	if !ok || g.Kind != KindChecklist || g.Body.(ai.DiscGroup).Name != "image-pull" {
		t.Fatalf("checklist: %+v %v", g, ok)
	}
}

// Entries are sorted by kind (rule, tree, checklist) then id.
func TestOrder(t *testing.T) {
	set := load(t)
	rank := map[string]int{}
	for i, k := range Kinds {
		rank[k] = i
	}
	for i := 1; i < len(set.Entries); i++ {
		a, b := set.Entries[i-1], set.Entries[i]
		if rank[a.Kind] > rank[b.Kind] || (a.Kind == b.Kind && a.ID >= b.ID) {
			t.Fatalf("out of order: %s %s, %s %s", a.Kind, a.ID, b.Kind, b.ID)
		}
	}
}

func TestDuplicateAndEmptyIDs(t *testing.T) {
	a := Entry{ID: "x", Kind: KindRule, Source: "a.yaml"}
	b := Entry{ID: "x", Kind: KindTree, Source: "b.yaml"}
	if _, err := NewSet([]Entry{a, b}); err == nil || !strings.Contains(err.Error(), "a.yaml") || !strings.Contains(err.Error(), "b.yaml") {
		t.Fatalf("duplicate: %v", err)
	}
	if _, err := NewSet([]Entry{{Kind: KindRule, Source: "c.yaml"}}); err == nil {
		t.Fatal("empty id accepted")
	}
}

func TestNilSources(t *testing.T) {
	if FromRules(nil) != nil || FromTrees(nil) != nil || FromChecklist(nil, "") != nil {
		t.Fatal("nil sources give entries")
	}
}

// EntryOf: the rule a conclusion names, a differential candidate's tree; nothing for the model, code stages, checklist
// ids, unknown rules or no conclusion.
func TestEntryOf(t *testing.T) {
	set := load(t)
	con := &contract.Conclusion{Category: "x"}
	for _, c := range []struct {
		d    contract.Diagnosis
		want string
	}{
		{contract.Diagnosis{By: "rule", Rule: "drift-resync", Conclusion: con}, "drift-resync@1"},
		{contract.Diagnosis{By: "rule", Rule: diffdx.RulePrefix + "node/kubelet_down", Conclusion: con}, "diffdx:node@1"},
		{contract.Diagnosis{By: "rule", Rule: "drift-resync"}, ""},                                  // no conclusion
		{contract.Diagnosis{By: "ai", Model: "m", Conclusion: con}, ""},                             // the model
		{contract.Diagnosis{By: "ai", Rule: "drift-resync", Conclusion: con}, ""},                   // not a rule-kind diagnosis
		{contract.Diagnosis{By: "rule", Rule: "peer-diff", Conclusion: con}, ""},                    // a stage that is code
		{contract.Diagnosis{By: "rule", Rule: "dep-localization", Conclusion: con}, ""},             // a stage that is code
		{contract.Diagnosis{By: "rule", Rule: PrefixChecklist + "image-pull", Conclusion: con}, ""}, // never concludes
		{contract.Diagnosis{By: "rule", Rule: "no-such-rule", Conclusion: con}, ""},
	} {
		if got := set.EntryOf(c.d); got != c.want {
			t.Errorf("%s/%s: %q, want %q", c.d.By, c.d.Rule, got, c.want)
		}
	}
	var none *Set
	if none.EntryOf(contract.Diagnosis{By: "rule", Rule: "drift-resync", Conclusion: con}) != "" {
		t.Fatal("nil set gives an entry")
	}
	if (Entry{ID: "a", Version: 3}).Ref() != "a@3" {
		t.Fatal("ref")
	}
}

func writeOverrides(t *testing.T, body string) string {
	t.Helper()
	p := t.TempDir() + "/ovr.yaml"
	if err := os.WriteFile(p, []byte("schema: knowledge-overrides/v1\noverrides:\n"+body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// Overrides only lower a status; an unknown id (strict) or a raised status is refused and changes nothing; StatusOf
// reads the result.
func TestOverrides(t *testing.T) {
	set := load(t)
	ovs, err := LoadOverrides(writeOverrides(t, "  - {id: drift-resync, status: demoted, reason: r, date: 2026-12-15}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := set.Apply(ovs, true); err != nil {
		t.Fatal(err)
	}
	d := contract.Diagnosis{By: "rule", Rule: "drift-resync", Conclusion: &contract.Conclusion{}}
	if ref, st := set.StatusOf(d); ref != "drift-resync@1" || st != StatusDemoted {
		t.Fatalf("status %s %s", ref, st)
	}
	if ref, st := set.StatusOf(contract.Diagnosis{By: "ai", Conclusion: &contract.Conclusion{}}); ref != "" || st != "" {
		t.Fatalf("model diagnosis: %s %s", ref, st)
	}
	promote, _ := LoadOverrides(writeOverrides(t, "  - {id: drift-resync, status: shadow, reason: r, date: 2026-12-15}\n"))
	if err := set.Apply(promote, true); err == nil || !strings.Contains(err.Error(), "only lower") {
		t.Fatalf("demoted → shadow: %v", err)
	}
	active, _ := LoadOverrides(writeOverrides(t, "  - {id: drift-resync, status: active, reason: r, date: 2026-12-15}\n"))
	if err := set.Apply(active, false); err == nil {
		t.Fatal("demoted → active accepted")
	}
	unknown, _ := LoadOverrides(writeOverrides(t, "  - {id: nope, status: shadow, reason: r, date: 2026-12-15}\n"))
	if err := set.Apply(unknown, true); err == nil || set.Apply(unknown, false) != nil {
		t.Fatalf("unknown id: strict %v", err)
	}
	if _, st := set.StatusOf(d); st != StatusDemoted {
		t.Fatalf("a refused override changed the status: %s", st)
	}
	for name, body := range map[string]string{
		"twice":    "  - {id: a, status: shadow, reason: r, date: 2026-12-15}\n  - {id: a, status: demoted, reason: r, date: 2026-12-15}\n",
		"no date":  "  - {id: a, status: shadow, reason: r}\n",
		"bad date": "  - {id: a, status: shadow, reason: r, date: 15.12.2026}\n",
		"no id":    "  - {status: shadow, reason: r, date: 2026-12-15}\n",
		"unknown":  "  - {id: a, status: shadow, reason: r, date: 2026-12-15, by: me}\n",
	} {
		if _, err := LoadOverrides(writeOverrides(t, body)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
