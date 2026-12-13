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
	"github.com/MIERAI/remedy-platform/internal/rule"
)

// makeDataset: three leak incidents (copies of the fixture) and two non-leak ones (flat heap, no restarts).
func makeDataset(t *testing.T) string {
	dir := t.TempDir()
	raw, err := os.ReadFile("../source/bundle/testdata/INC-1999.json")
	if err != nil {
		t.Fatal(err)
	}
	write := func(id string, leak bool) {
		var m map[string]any
		json.Unmarshal(raw, &m)
		m["incident_id"] = id
		if !leak {
			series := m["metrics"].(map[string]any)["series"].(map[string]any)
			pts := series["jvm_heap_used"].([]any)
			for _, p := range pts {
				p.([]any)[1] = 1e8
			}
			m["kubernetes"].(map[string]any)["pod_snapshot"].([]any)[0].(map[string]any)["restart_count"] = 0
			m["ground_truth"].(map[string]any)["root_cause_category"] = "cpu_saturation"
			m["logs"].(map[string]any)["kubectl"].(map[string]any)["previous_instance"].(map[string]any)["exception_hits"] = []any{}
		}
		b, _ := json.Marshal(m)
		os.WriteFile(filepath.Join(dir, id+".json"), b, 0o644)
	}
	write("INC-1990", true)
	write("INC-1991", true)
	write("INC-1992", true)
	write("INC-1993", false)
	write("INC-1994", false)
	return dir
}

func gitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
}

// makeLedger: a ledger repo whose main branch holds the eval outcomes + cases.
func makeLedger(t *testing.T) string {
	repo := t.TempDir()
	gitRun(t, repo, "init", "-q", "-b", "main")
	l := DirLedger{Dir: repo}
	at := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	add := func(id, cat, human string) {
		o := contract.Outcome{Schema: contract.SchemaOutcome, Incident: id, Category: cat, Layer: contract.L3Code, By: "ai", State: "report-only", Human: human, At: at}
		c := &contract.Case{Schema: contract.SchemaCase, ID: id, Recorded: map[string]contract.Recorded{
			"metric:jvm_heap_used:delta": {Source: "bundle", Query: "metric:jvm_heap_used:delta", Value: ptr(4.2e8)}},
			Expect: contract.CaseExpect{NoMatch: true}}
		if _, err := l.RecordOutcome(context.Background(), o, c); err != nil {
			t.Fatal(err)
		}
	}
	add("INC-1990", "memory_leak", "correct")
	add("INC-1991", "memory_leak", "correct")
	add("INC-1992", "memory_leak", "correct")
	add("INC-1993", "cpu_saturation", "correct")
	add("INC-1994", "memory_leak", "incorrect") // wrong AI diagnosis: not a source case
	gitRun(t, repo, "add", "-A")
	gitRun(t, repo, "commit", "-q", "-m", "eval outcomes")
	return repo
}

func ptr(f float64) *float64 { return &f }

const overfit = `{"schema":"rule/v1","id":"heap-leak","category":"memory_leak","when":{"target_kind":["k8s-workload"]},
 "evidence":[{"name":"heap_growth","source":"bundle","query":"metric:jvm_heap_used:delta"}],
 "match":"heap_growth >= 0","cause":"堆内存泄漏","layer":"L3",
 "fix":{"plugin":"issue","op":"open-issue","fields":{"title":"堆内存泄漏"}},"priority":10}`

const good = `{"schema":"rule/v1","id":"heap-leak","category":"memory_leak","when":{"target_kind":["k8s-workload"]},
 "evidence":[{"name":"heap_growth","source":"bundle","query":"metric:jvm_heap_used:delta"},{"name":"restarts","source":"bundle","query":"k8s:restart_count"}],
 "match":"heap_growth > 2e8 && restarts >= 1","cause":"堆内存持续增长直到被 OOM 杀掉（泄漏）","layer":"L3",
 "excludes":["只加内存上限：只会推迟 OOM"],
 "fix":{"plugin":"issue","op":"open-issue","fields":{"title":"堆内存泄漏"}},"priority":10}`

type fakeModel struct {
	replies []string
	prompts []string
}

func (f *fakeModel) ID() string { return "fake-strong" }
func (f *fakeModel) Complete(_ context.Context, p string) (string, error) {
	f.prompts = append(f.prompts, p)
	r := f.replies[0]
	if len(f.replies) > 1 {
		f.replies = f.replies[1:]
	}
	return r, nil
}

func TestLearnDraftsValidatesAndOpensPR(t *testing.T) {
	ctx := context.Background()
	repo := makeLedger(t)
	forge := localgit.New()
	data, err := LoadFromForge(ctx, forge, repo)
	if err != nil {
		t.Fatal(err)
	}
	if len(data.Outcomes) != 5 || len(data.Cases) != 5 {
		t.Fatalf("data: %d outcomes %d cases", len(data.Outcomes), len(data.Cases))
	}
	set, _ := rule.NewSet(nil)
	m := &fakeModel{replies: []string{overfit, good}}
	props, notes, err := Run(ctx, Config{Data: data, Rules: set, Dataset: makeDataset(t), Model: m, Proposer: ForgeProposer{forge, repo}})
	if err != nil {
		t.Fatal(err)
	}
	if len(props) != 1 {
		t.Fatalf("proposals %d, notes %v", len(props), notes)
	}
	p := props[0]
	if !p.Valid || p.Attempts != 2 || p.PR == nil || p.PR.State != "open" {
		t.Fatalf("proposal: valid=%v attempts=%d pr=%+v problems=%v", p.Valid, p.Attempts, p.PR, p.Problems)
	}
	// the first draft was rejected for a false positive, and the model was told why
	if !strings.Contains(m.prompts[1], "false positive: matches INC-1993") {
		t.Errorf("feedback missing:\n%s", m.prompts[1])
	}
	// INC-1994 (an incorrect AI diagnosis) is not a source case but is checked as "other"
	var saw1994 bool
	for _, r := range p.Table {
		if r.Case == "INC-1994" {
			saw1994 = !r.Positive && !r.Matched
		}
	}
	if !saw1994 {
		t.Errorf("table: %+v", p.Table)
	}
	// cpu_saturation had only one correct case: noted, not drafted
	if len(notes) != 1 || !strings.Contains(notes[0], "cpu_saturation") {
		t.Errorf("notes %v", notes)
	}
	// branch content: the rule parses, cases replay; main is untouched (never merged)
	meta, err := forge.Show(ctx, repo, p.Branch)
	if err != nil || meta.State != "open" || !strings.Contains(meta.Body, "不命中其他案例") {
		t.Fatalf("meta %+v %v", meta, err)
	}
	out, _ := exec.Command("git", "-C", repo, "show", p.Branch+":rules/heap-leak.yaml").CombinedOutput()
	if _, err := rule.Parse(out, "branch"); err != nil {
		t.Fatalf("rule on branch: %v\n%s", err, out)
	}
	files, _ := exec.Command("git", "-C", repo, "ls-tree", "-r", "--name-only", p.Branch).CombinedOutput()
	if !strings.Contains(string(files), "cases/memory_leak/heap-leak-inc-1990.json") {
		t.Errorf("files on branch:\n%s", files)
	}
	mainFiles, _ := exec.Command("git", "-C", repo, "ls-tree", "-r", "--name-only", "main").CombinedOutput()
	if strings.Contains(string(mainFiles), "rules/") {
		t.Error("rule landed on main")
	}
	// the drafting prompt carried only synthetic case data and no ground truth
	if strings.Contains(m.prompts[0], "ground_truth") || strings.Contains(m.prompts[0], "INC-0") {
		t.Error("prompt leak")
	}
}

func TestLogOnlyRuleRejected(t *testing.T) {
	ctx := context.Background()
	repo := makeLedger(t)
	data, _ := LoadFromForge(ctx, localgit.New(), repo)
	logOnly := `{"schema":"rule/v1","id":"oom-log","category":"memory_leak","when":{"target_kind":["k8s-workload"]},
	 "evidence":[{"name":"oom","source":"bundle","query":"logs:grep:OutOfMemoryError"}],"match":"oom >= 1","cause":"x","layer":"L3",
	 "fix":{"plugin":"issue","op":"open-issue","fields":{"title":"x"}}}`
	set, _ := rule.NewSet(nil)
	props, _, err := Run(ctx, Config{Data: data, Rules: set, Dataset: makeDataset(t), Model: &fakeModel{replies: []string{logOnly}}, MaxAttempts: 2})
	if err != nil || len(props) != 1 || props[0].Valid || !strings.Contains(strings.Join(props[0].Problems, " "), "log text") {
		t.Fatalf("%+v %v", props, err)
	}
}

func TestVacuousTrustedEvidenceRejected(t *testing.T) {
	ctx := context.Background()
	repo := makeLedger(t)
	data, _ := LoadFromForge(ctx, localgit.New(), repo)
	// a log count plus a vacuous k8s condition: passes "has non-log evidence" but logs alone decide
	gamed := `{"schema":"rule/v1","id":"oom-log","category":"memory_leak","when":{"target_kind":["k8s-workload"]},
	 "evidence":[{"name":"oom","source":"bundle","query":"logs:grep:OutOfMemoryError"},{"name":"restarts","source":"bundle","query":"k8s:restart_count"}],
	 "match":"oom >= 1 && restarts >= 0","cause":"x","layer":"L3","fix":{"plugin":"issue","op":"open-issue","fields":{"title":"x"}}}`
	set, _ := rule.NewSet(nil)
	props, _, err := Run(ctx, Config{Data: data, Rules: set, Dataset: makeDataset(t), Model: &fakeModel{replies: []string{gamed}}, MaxAttempts: 1})
	if err != nil || len(props) != 1 || props[0].Valid || !strings.Contains(strings.Join(props[0].Problems, " "), "log-triggerable") {
		t.Fatalf("%+v %v", props, err)
	}
}

func TestModelMayGiveUp(t *testing.T) {
	ctx := context.Background()
	data, _ := LoadFromForge(ctx, localgit.New(), makeLedger(t))
	set, _ := rule.NewSet(nil)
	m := &fakeModel{replies: []string{`{"give_up":"only log text separates these"}`}}
	props, _, err := Run(ctx, Config{Data: data, Rules: set, Dataset: makeDataset(t), Model: m})
	if err != nil || len(props) != 1 || !props[0].GaveUp || props[0].Valid || len(m.prompts) != 1 {
		t.Fatalf("%+v %v", props, err)
	}
}

func TestCoveredCategorySkipped(t *testing.T) {
	ctx := context.Background()
	repo := makeLedger(t)
	data, _ := LoadFromForge(ctx, localgit.New(), repo)
	c, err := rule.Compile(mustRule(good))
	if err != nil {
		t.Fatal(err)
	}
	set, _ := rule.NewSet([]*rule.Compiled{c})
	cands, notes := Candidates(data, set, 3)
	if len(cands) != 0 || !strings.Contains(strings.Join(notes, " "), "已有规则 heap-leak") {
		t.Errorf("cands %v notes %v", cands, notes)
	}
}

func mustRule(s string) contract.Rule {
	var r contract.Rule
	if err := json.Unmarshal([]byte(s), &r); err != nil {
		panic(err)
	}
	return r
}

func TestDataRuleDropsCompanyCases(t *testing.T) {
	d := &Data{Cases: map[string]*contract.Case{"INC-0001": {ID: "INC-0001"}}}
	set, _ := rule.NewSet(nil)
	props, _, err := Run(context.Background(), Config{Data: d, Rules: set, Dataset: t.TempDir(), Model: &fakeModel{replies: []string{good}}})
	if err != nil || len(props) != 0 || len(d.Cases) != 0 {
		t.Fatalf("company case not dropped: %v %v %v", props, err, d.Cases)
	}
}

// VerifiedOnly: only cases whose fix verifiably removed the cause count; an alert-only resolution, a rollout cure
// and a report-only outcome do not. Off: every correct AI case counts, as before.
func TestCandidatesVerifiedOnly(t *testing.T) {
	cases := map[string]*contract.Case{}
	var outs []contract.Outcome
	add := func(id, state, cure string, verified ...string) {
		cases[id] = &contract.Case{ID: id}
		outs = append(outs, contract.Outcome{Incident: id, Category: "memory_leak", By: "ai", Human: "correct", State: state, Cure: cure, Verified: verified})
	}
	add("INC-1", contract.OutcomeResolved, contract.CureCauseRemoved, contract.VerifiedSymptom, contract.VerifiedCause)
	add("INC-2", contract.OutcomeResolved, "", contract.VerifiedSymptom, contract.VerifiedCause)   // verify.cure off: the cause check decides
	add("INC-3", contract.OutcomeResolved, "", contract.VerifiedSymptom, contract.VerifiedTrigger) // the alert alone
	add("INC-4", contract.OutcomeResolved, contract.CureRollout, contract.VerifiedSymptom)         // the pods were replaced
	add("INC-5", "report-only", "")                                                                // never acted on
	d := &Data{Outcomes: outs, Cases: cases}

	if c, _ := CandidatesOf(d, nil, 3, false); len(c) != 1 || len(c[0].Cases) != 5 {
		t.Fatalf("off: %+v", c)
	}
	c, notes := CandidatesOf(d, nil, 3, true)
	if len(c) != 0 || !strings.Contains(strings.Join(notes, " "), "只有 2 个确认正确且原因确已去掉") || !strings.Contains(strings.Join(notes, " "), "另有 3 个") {
		t.Fatalf("on: %+v %v", c, notes)
	}
	if c, _ := CandidatesOf(d, nil, 2, true); len(c) != 1 || strings.Join(c[0].Cases, ",") != "INC-1,INC-2" {
		t.Fatalf("on, min 2: %+v", c)
	}
	// a category with no verified case at all is still reported, not silently dropped
	d2 := &Data{Outcomes: outs[2:], Cases: cases}
	if c, notes := CandidatesOf(d2, nil, 1, true); len(c) != 0 || !strings.Contains(strings.Join(notes, " "), "只有 0 个") {
		t.Fatalf("none verified: %+v %v", c, notes)
	}
}
