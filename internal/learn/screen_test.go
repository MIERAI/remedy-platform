package learn

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/forge/localgit"
	"github.com/MIERAI/remedy-platform/internal/knowledge"
	"github.com/MIERAI/remedy-platform/internal/rule"
)

// distinctDataset: makeDataset with the three leaks' heap growth scaled apart (three instances, not one copied).
func distinctDataset(t *testing.T) string {
	dir := makeDataset(t)
	for i, id := range []string{"INC-1990", "INC-1991", "INC-1992"} {
		p := filepath.Join(dir, id+".json")
		raw, _ := os.ReadFile(p)
		var m map[string]any
		json.Unmarshal(raw, &m)
		for _, pt := range m["metrics"].(map[string]any)["series"].(map[string]any)["jvm_heap_used"].([]any) {
			pt.([]any)[1] = pt.([]any)[1].(float64) * (1 + 0.25*float64(i))
		}
		b, _ := json.Marshal(m)
		os.WriteFile(p, b, 0o644)
	}
	return dir
}

// verifiedLedger: the leaks were fixed and the cause check held; INC-1993 (cpu) too; INC-1994 was a wrong diagnosis.
func verifiedLedger(t *testing.T) string {
	repo := t.TempDir()
	gitRun(t, repo, "init", "-q", "-b", "main")
	l := DirLedger{Dir: repo}
	at := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	add := func(id, cat, human string, fixed bool) {
		o := contract.Outcome{Schema: contract.SchemaOutcome, Incident: id, Category: cat, Layer: contract.L3Code, By: "ai", State: "report-only", Human: human, At: at}
		if fixed {
			o.State, o.Verified = contract.OutcomeResolved, []string{contract.VerifiedSymptom, contract.VerifiedCause}
		}
		c := &contract.Case{Schema: contract.SchemaCase, ID: id, Recorded: map[string]contract.Recorded{
			"metric:jvm_heap_used:delta": {Source: "bundle", Query: "metric:jvm_heap_used:delta", Value: ptr(4.2e8)}},
			Expect: contract.CaseExpect{NoMatch: true}}
		if _, err := l.RecordOutcome(context.Background(), o, c); err != nil {
			t.Fatal(err)
		}
	}
	add("INC-1990", "memory_leak", "correct", true)
	add("INC-1991", "memory_leak", "correct", true)
	add("INC-1992", "memory_leak", "correct", true)
	add("INC-1993", "cpu_saturation", "correct", true)
	add("INC-1994", "memory_leak", "incorrect", false)
	gitRun(t, repo, "add", "-A")
	gitRun(t, repo, "commit", "-q", "-m", "outcomes")
	return repo
}

// learn --verified-only → screen → a shadow entry file on the PR branch, never active, never on main.
func TestLearnVerifiedOnlyEmitsScreenedShadowEntry(t *testing.T) {
	ctx := context.Background()
	repo := verifiedLedger(t)
	forge := localgit.New()
	data, err := LoadFromForge(ctx, forge, repo)
	if err != nil {
		t.Fatal(err)
	}
	set, _ := rule.NewSet(nil)
	now := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	props, _, err := Run(ctx, Config{Data: data, Rules: set, Dataset: distinctDataset(t), Model: &fakeModel{replies: []string{good}},
		VerifiedOnly: true, Proposer: ForgeProposer{forge, repo}, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	if len(props) != 1 || props[0].Rejected || props[0].PR == nil || props[0].Screen == nil || !props[0].Screen.Pass {
		t.Fatalf("%+v", props)
	}
	p := props[0]
	// screened on INC-1993 (correct cpu); INC-1994 has no truth (a wrong diagnosis without the actual category)
	if p.Screen.Cases != 1 || p.Screen.Signatures != 3 || len(p.Screen.VerifiedCases) != 3 || !strings.Contains(p.PRBody, "胸腺筛选") {
		t.Fatalf("screen %+v\n%s", p.Screen, p.PRBody)
	}
	out, _ := exec.Command("git", "-C", repo, "show", p.Branch+":rules/heap-leak.yaml").CombinedOutput()
	rs, err := rule.Parse(out, "branch")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	env := rs[0].Knowledge
	if env == nil || env.Status != knowledge.StatusShadow || env.Version != 1 || env.Provenance.By != knowledge.ByModel ||
		env.Provenance.Ref != "fake-strong" || strings.Join(env.Provenance.Incidents, ",") != "INC-1990,INC-1991,INC-1992" ||
		env.Screening == nil || env.Screening.Result != contract.ScreenPass || len(env.History) != 1 || env.History[0].To != knowledge.StatusShadow {
		t.Fatalf("envelope %+v\n%s", env, out)
	}
	// loaded as a knowledge entry: shadow, learned
	es := knowledge.FromRules(&rule.Set{Rules: rs})
	if es[0].Status != knowledge.StatusShadow || es[0].Provenance.By != knowledge.ByModel || !es[0].Since.Equal(now) {
		t.Fatalf("%+v", es[0])
	}
	mainFiles, _ := exec.Command("git", "-C", repo, "ls-tree", "-r", "--name-only", "main").CombinedOutput()
	if strings.Contains(string(mainFiles), "rules/") {
		t.Error("rule landed on main")
	}
}

// Three copies of one incident are one instance: the screen rejects the candidate and nothing is proposed.
func TestLearnVerifiedOnlyRejectsCopies(t *testing.T) {
	ctx := context.Background()
	repo := verifiedLedger(t)
	forge := localgit.New()
	data, _ := LoadFromForge(ctx, forge, repo)
	set, _ := rule.NewSet(nil)
	props, _, err := Run(ctx, Config{Data: data, Rules: set, Dataset: makeDataset(t), Model: &fakeModel{replies: []string{good}},
		VerifiedOnly: true, Proposer: ForgeProposer{forge, repo}})
	if err != nil {
		t.Fatal(err)
	}
	if len(props) != 1 || !props[0].Rejected || props[0].PR != nil || props[0].Screen.Signatures != 1 ||
		!strings.Contains(strings.Join(props[0].Screen.Reasons, ";"), "1 distinct feature signatures") {
		t.Fatalf("%+v", props)
	}
	if out, _ := exec.Command("git", "-C", repo, "branch", "--list", "remedy/learn-*").CombinedOutput(); strings.TrimSpace(string(out)) != "" {
		t.Errorf("branch opened: %s", out)
	}
	// a look-alike corpus case it fires on rejects it too
	data, _ = LoadFromForge(ctx, forge, repo) // Run drops nothing here, but reload: it may edit Data.Cases
	look := &contract.Case{Schema: contract.SchemaCase, ID: "lookalike-heap", Expect: contract.CaseExpect{NoMatch: true},
		Symptom: contract.Symptom{ID: "lookalike-heap", Kind: "custom", Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "api"}}, Recorded: map[string]contract.Recorded{
			"heap_growth": {Value: ptr(9e8)}, "restarts": {Value: ptr(2)}}}
	props, _, err = Run(ctx, Config{Data: data, Rules: set, Dataset: distinctDataset(t), Model: &fakeModel{replies: []string{good}},
		VerifiedOnly: true, Proposer: ForgeProposer{forge, repo}, ScreenCorpus: []knowledge.ScreenCase{knowledge.CaseScreen(look, knowledge.CaseCorpus, "")}})
	if err != nil || len(props) != 1 || !props[0].Rejected || len(props[0].Screen.WrongFires) != 1 {
		t.Fatalf("%v %+v", err, props)
	}
}
