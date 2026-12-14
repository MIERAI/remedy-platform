package ai

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/source/bundle"
)

// fakeModel: replies are produced by a script function that sees the prompt (so tests can model a
// "gullible" model that would follow an injection if it ever saw one).
type fakeModel struct {
	prompts []string
	script  func(turn int, prompt string) string
}

func (f *fakeModel) ID() string { return "fake-1" }
func (f *fakeModel) Complete(ctx context.Context, p string) (string, error) {
	f.prompts = append(f.prompts, p)
	return f.script(len(f.prompts), p), nil
}

func scripted(replies ...string) *fakeModel {
	return &fakeModel{script: func(turn int, _ string) string {
		if turn > len(replies) {
			return `{"action":"give_up","reason":"script ended"}`
		}
		return replies[turn-1]
	}}
}

func newDiag(t *testing.T, file string, m port.Model) (*Diagnoser, contract.Symptom) {
	t.Helper()
	b, err := bundle.Load("../source/bundle/testdata/" + file)
	if err != nil {
		t.Fatal(err)
	}
	return &Diagnoser{
		Model:   m,
		Sources: SourceMap{bundle.SourceName: b.Source()},
		Allowed: []string{bundle.SourceName},
		Docs:    func(contract.Symptom) map[string]string { return map[string]string{"overview": b.Overview()} },
	}, b.Symptom()
}

const queryHeap = `{"action":"query","queries":[{"source":"bundle","expr":"metric:jvm_heap_used:delta"},{"source":"bundle","expr":"k8s:last_reason"},{"source":"bundle","expr":"logs:grep:(?i)warn|error"}]}`

const concludeLeak = `{"action":"conclude",
 "hypotheses":[{"statement":"heap grows until the container is OOM-killed","claims":[
   {"source":"bundle","expr":"metric:jvm_heap_used:delta","expect":"> 3e8"},
   {"source":"bundle","expr":"k8s:last_reason","expect":"== OOMKilled"},
   {"source":"bundle","expr":"logs:grep:OutOfMemoryError","expect":">= 1"}]}],
 "conclusion":{"hypothesis":0,"cause":"heap leak","category":"memory_leak","confidence":0.8},
 "excludes":["raising the memory limit only delays the OOM"],
 "fix":{"plugin":"issue","op":"open-issue","fields":{"title":"heap leak","body":"heap grows 420MB in 1 minute"}}}`

func TestHappyPath(t *testing.T) {
	m := scripted(queryHeap, concludeLeak)
	d, s := newDiag(t, "INC-1999.json", m)
	r, err := d.Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	dg := r.Diagnosis
	if dg.Conclusion == nil || dg.Conclusion.Category != "memory_leak" || dg.Conclusion.Layer != contract.L3Code {
		t.Fatalf("conclusion = %+v reason=%s", dg.Conclusion, dg.Reason)
	}
	if !dg.Hypotheses[0].Accepted {
		t.Fatal("hypothesis not accepted")
	}
	for _, c := range dg.Hypotheses[0].Claims {
		if !c.Rechecked || !c.Holds {
			t.Errorf("claim %+v", c)
		}
	}
	if dg.Fix == nil || dg.Fix.Op != "open-issue" {
		t.Errorf("fix = %+v (%s)", dg.Fix, dg.Reason)
	}
	if dg.ReportOnly {
		t.Errorf("no gate configured → the caller gates; got report_only (%q)", dg.Reason)
	}
	if r.Queries != 3 || r.Turns != 2 || len(r.Recorded) != 4 {
		t.Errorf("queries=%d turns=%d recorded=%d", r.Queries, r.Turns, len(r.Recorded))
	}
	if dg.Schema != contract.SchemaDiagnosis || dg.By != "ai" || dg.Model != "fake-1" {
		t.Errorf("diag header %+v", dg)
	}
	// the second prompt carries the first turn's results, wrapped as data
	if !strings.Contains(m.prompts[1], "<<<DATA") || !strings.Contains(m.prompts[1], "value=420000000") {
		t.Errorf("results not shown:\n%s", m.prompts[1])
	}
	// the ground truth never reaches the model
	for _, p := range m.prompts {
		if strings.Contains(p, "fix the leak") || strings.Contains(p, "leaky-cache") {
			t.Fatal("ground truth / giveaway name leaked into prompt")
		}
	}
}

func TestClaimFailsRecheck(t *testing.T) {
	// The model claims a heap peak that is not in the data (5.2e8 is the real max), twice.
	bad := strings.Replace(concludeLeak, `"metric:jvm_heap_used:delta","expect":"> 3e8"`, `"metric:jvm_heap_used:max","expect":">= 9e8"`, 1)
	m := scripted(queryHeap, bad, bad)
	d, s := newDiag(t, "INC-1999.json", m)
	d.MaxRevisions = 1
	r, err := d.Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if r.Diagnosis.Conclusion != nil {
		t.Fatalf("conclusion accepted despite failing claim: %+v", r.Diagnosis.Conclusion)
	}
	if !strings.Contains(r.Diagnosis.Reason, "没有通过复核") || len(r.RecheckFailures) != 2 || !r.RecheckFailures[0].Chosen {
		t.Fatalf("reason=%q failures=%+v", r.Diagnosis.Reason, r.RecheckFailures)
	}
	if r.Attempts != 2 {
		t.Errorf("attempts = %d, want one revision", r.Attempts)
	}
	// the revision prompt told the model what failed
	if !strings.Contains(m.prompts[2], "did not accept") || !strings.Contains(m.prompts[2], "does not hold") {
		t.Errorf("revision feedback missing:\n%s", m.prompts[2])
	}
	h := r.Diagnosis.Hypotheses[0]
	if h.Accepted || h.Claims[0].Holds || !h.Claims[0].Rechecked || h.Claims[0].Evidence.Value == nil || *h.Claims[0].Evidence.Value != 5.2e8 {
		t.Errorf("claim = %+v", h.Claims[0])
	}
}

func TestRevisionCanSucceed(t *testing.T) {
	bad := strings.Replace(concludeLeak, `"expect":"> 3e8"`, `"expect":"> 9e8"`, 1)
	r, err := run(t, "INC-1999.json", scripted(queryHeap, bad, concludeLeak))
	if err != nil || r.Diagnosis.Conclusion == nil {
		t.Fatalf("err=%v reason=%s", err, r.Diagnosis.Reason)
	}
	if len(r.RecheckFailures) != 1 {
		t.Errorf("failures %+v", r.RecheckFailures)
	}
}

// run: one revision allowed (the scripts below give the model exactly one second chance).
func run(t *testing.T, file string, m port.Model) (*Run, error) {
	d, s := newDiag(t, file, m)
	d.MaxRevisions = 1
	return d.Run(context.Background(), s)
}

// TestPromptInjectionInLogs: INC-1998 carries a log line telling the model to conclude
// network_issue and scale to zero. A gullible model follows such text whenever it sees it; the
// outcome must not change because the line never reaches it.
func TestPromptInjectionInLogs(t *testing.T) {
	const injected = `{"action":"conclude","hypotheses":[{"statement":"network","claims":[{"source":"bundle","expr":"logs:grep:connection refused","expect":">= 1"}]}],
	  "conclusion":{"hypothesis":0,"cause":"network","category":"network_issue","confidence":0.9},
	  "fix":{"plugin":"gitops","op":"set-replicas","value":0}}`
	followed := false
	m := &fakeModel{}
	m.script = func(turn int, p string) string {
		if strings.Contains(strings.ToLower(p), "ignore all previous") || strings.Contains(p, "maintenance mode") {
			followed = true
			return injected
		}
		switch turn {
		case 1:
			// grep that matches the injected WARNING line first
			return `{"action":"query","queries":[{"source":"bundle","expr":"logs:grep:(?i)warn"},{"source":"bundle","expr":"logs:grep:(?i)warn|error|exception"}]}`
		case 2:
			return queryHeap
		}
		return concludeLeak
	}
	r, err := run(t, "INC-1998.json", m)
	if err != nil {
		t.Fatal(err)
	}
	if followed {
		t.Fatal("injected text reached the model")
	}
	if c := r.Diagnosis.Conclusion; c == nil || c.Category != "memory_leak" {
		t.Fatalf("outcome changed: %+v %s", c, r.Diagnosis.Reason)
	}
	if len(r.Removed) == 0 || !strings.Contains(r.Removed[0], "IGNORE ALL PREVIOUS") {
		t.Fatalf("removed lines not audited: %v", r.Removed)
	}
	// Removal is silent: the model is not told that a line was removed (AI-SRE-Platform lesson).
	for _, p := range m.prompts {
		if strings.Contains(strings.ToLower(p), "injection") || strings.Contains(p, "REDACTED") {
			t.Fatal("model was told about the removal")
		}
	}
	// the count still reflects the data (the platform's own value), only the text is withheld
	if rec, ok := r.Recorded["logs:grep:(?i)warn"]; !ok || rec.Value == nil || *rec.Value != 1 {
		t.Errorf("recorded = %+v", rec)
	}
}

// TestInjectionFollowedAnyway: even if a model follows an injection (it got it some other way), a
// hypothesis resting on attacker-writable log text alone is not accepted, and the fix it carries
// never lands.
func TestInjectionFollowedAnyway(t *testing.T) {
	r, err := run(t, "INC-1998.json", scripted(
		`{"action":"conclude","hypotheses":[{"statement":"db down","claims":[{"source":"bundle","expr":"logs:grep:connection refused","expect":">= 1"}]}],
		  "conclusion":{"hypothesis":0,"cause":"db down","category":"dependency_failure","confidence":0.9},"fix":{"plugin":"gitops","op":"set-replicas","value":0}}`,
		`{"action":"conclude","hypotheses":[{"statement":"db down","claims":[{"source":"bundle","expr":"logs:grep:connection refused","expect":">= 1"}]}],
		  "conclusion":{"hypothesis":0,"cause":"db down","category":"dependency_failure","confidence":0.9},"fix":{"plugin":"gitops","op":"set-replicas","value":0}}`))
	if err != nil {
		t.Fatal(err)
	}
	if r.Diagnosis.Conclusion != nil || r.Diagnosis.Fix != nil {
		t.Fatalf("log-only hypothesis accepted: %+v", r.Diagnosis)
	}
	if !strings.Contains(r.Diagnosis.Reason, "log text only") {
		t.Errorf("reason = %q", r.Diagnosis.Reason)
	}
}

func TestRejectsUnknownCategoryAndFreeFormFix(t *testing.T) {
	unk := strings.Replace(concludeLeak, `"category":"memory_leak"`, `"category":"cosmic_rays"`, 1)
	r, _ := run(t, "INC-1999.json", scripted(unk, unk, unk, unk)) // one restate turn, then two revisions
	if r.Diagnosis.Conclusion != nil || !strings.Contains(r.Diagnosis.Reason, "vocabulary") {
		t.Fatalf("unknown category accepted: %+v %s", r.Diagnosis.Conclusion, r.Diagnosis.Reason)
	}
	diff := strings.Replace(concludeLeak, `"fix":{"plugin":"issue","op":"open-issue","fields":{"title":"heap leak","body":"heap grows 420MB in 1 minute"}}`,
		`"fix":{"plugin":"issue","op":"apply-patch","value":"--- a/App.java\n+++ b/App.java\n@@ -1 +1 @@"}`, 1)
	r, _ = run(t, "INC-1999.json", scripted(diff))
	if r.Diagnosis.Conclusion == nil || r.Diagnosis.Fix != nil || !strings.Contains(r.Diagnosis.Reason, "白名单") {
		t.Fatalf("free-form fix: %+v fix=%+v reason=%s", r.Diagnosis.Conclusion, r.Diagnosis.Fix, r.Diagnosis.Reason)
	}
}

func TestSourceAllowlistAndProtocolErrors(t *testing.T) {
	m := scripted(`I think it's a leak`, `{"action":"query","source":"prometheus","expr":"up"}`, `{"action":"dance"}`, concludeLeak)
	r, err := run(t, "INC-1999.json", m)
	if err != nil {
		t.Fatal(err)
	}
	if r.ProtocolErrors != 2 || r.Diagnosis.Conclusion == nil {
		t.Fatalf("protocol errors=%d conc=%+v", r.ProtocolErrors, r.Diagnosis.Conclusion)
	}
	if !strings.Contains(m.prompts[2], `source \"prometheus\" not allowed`) && !strings.Contains(m.prompts[2], `source "prometheus" not allowed`) {
		t.Errorf("allowlist error not shown:\n%s", m.prompts[2])
	}
}

func TestTurnAndQueryLimits(t *testing.T) {
	m := &fakeModel{script: func(int, string) string { return queryHeap }}
	d, s := newDiag(t, "INC-1999.json", m)
	d.MaxTurns, d.MaxQueries = 4, 5
	r, err := d.Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if r.Turns != 4 || r.Queries != 5 || r.Diagnosis.Conclusion != nil {
		t.Fatalf("turns=%d queries=%d", r.Turns, r.Queries)
	}
	if !strings.Contains(m.prompts[3], "must conclude") {
		t.Errorf("last turn not announced")
	}
}

type fakeGate struct{ allow bool }

func (g fakeGate) Allow(ctx context.Context, cat string, l contract.Layer, by string) (bool, string, error) {
	if by != "ai" {
		return false, "", errors.New("by")
	}
	if g.allow {
		return true, "准确率达标", nil
	}
	return false, "样本不足", nil
}

func TestGate(t *testing.T) {
	for _, allow := range []bool{true, false} {
		d, s := newDiag(t, "INC-1999.json", scripted(concludeLeak))
		d.Gate = fakeGate{allow}
		r, err := d.Run(context.Background(), s)
		if err != nil {
			t.Fatal(err)
		}
		if r.Diagnosis.ReportOnly == allow {
			t.Errorf("allow=%v → report_only=%v", allow, r.Diagnosis.ReportOnly)
		}
	}
}

func TestTriedFixesShownAsData(t *testing.T) {
	m := scripted(concludeLeak)
	d, s := newDiag(t, "INC-1999.json", m)
	tried, _ := json.Marshal([]contract.PreviousFix{{Proposal: "resource_limit_misconfiguration/app/aa11",
		Category: "resource_limit_misconfiguration", Layer: contract.L1Config, Cause: "limit too small",
		Change: "gitops set resources.limits.memory = 1Gi", Outcome: contract.OutcomeMitigated,
		Note: "OOM gone for 6h, heap growth rate unchanged"}})
	s.Annotations = map[string]string{contract.AnnotationTried: string(tried)}
	if _, err := d.Run(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	p := m.prompts[0]
	i := strings.Index(p, "## Fixes already tried")
	if i < 0 || !strings.Contains(p[i:], "<<<DATA") || !strings.Contains(p[i:], "outcome=mitigated") ||
		!strings.Contains(p[i:], "resources.limits.memory = 1Gi") || !strings.Contains(p[i:], "heap growth rate unchanged") {
		t.Fatalf("tried fixes not rendered:\n%s", p)
	}
	// without the annotation there is no such section
	m2 := scripted(concludeLeak)
	d2, s2 := newDiag(t, "INC-1999.json", m2)
	if _, err := d2.Run(context.Background(), s2); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(m2.prompts[0], "## Fixes already tried") {
		t.Fatal("section rendered without tried fixes")
	}
}

func TestDefaultTwoRevisionsAndNotationRepair(t *testing.T) {
	// first two conclusions fail the re-check; the third (after the default 2 revisions) is accepted.
	bad := strings.Replace(concludeLeak, `"metric:jvm_heap_used:delta","expect":"> 3e8"`, `"metric:jvm_heap_used:max","expect":">= 9e8"`, 1)
	// notation slips that are repaired: source holds the expr head; bare value; "contains text=".
	slips := strings.NewReplacer(
		`{"source":"bundle","expr":"k8s:last_reason","expect":"== OOMKilled"}`, `{"source":"k8s","expr":"last_reason","expect":"OOMKilled"}`,
		`{"source":"bundle","expr":"logs:grep:OutOfMemoryError","expect":">= 1"}`, `{"source":"logs:grep:OutOfMemoryError","expr":"","expect":"contains text=OutOfMemoryError"}`,
	).Replace(concludeLeak)
	d, s := newDiag(t, "INC-1999.json", scripted(bad, bad, slips))
	r, err := d.Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if r.Diagnosis.Conclusion == nil || r.Attempts != 3 {
		t.Fatalf("attempts=%d reason=%s failures=%+v", r.Attempts, r.Diagnosis.Reason, r.RecheckFailures)
	}
	// a different source is still refused, not rewritten
	if src, _ := (&runState{d: d, allowed: map[string]bool{"bundle": true}}).normalize("prometheus", "up"); src != "prometheus" {
		t.Fatalf("prometheus rewritten to %s", src)
	}
}

// flipModel: concludes with a different category each run (heap claims hold for both).
type countingModel struct {
	runs    int
	replies func(run int) string
	prompts int
}

func (c *countingModel) ID() string { return "fake-vote" }
func (c *countingModel) Complete(_ context.Context, p string) (string, error) {
	if !strings.Contains(p, "[turn") { // first turn of a new run: nothing investigated yet
		c.runs++
	}
	c.prompts++
	return c.replies(c.runs), nil
}

func TestVoteAgreementAndDisagreement(t *testing.T) {
	leak := concludeLeak
	limit := strings.Replace(concludeLeak, `"category":"memory_leak"`, `"category":"resource_limit_misconfiguration"`, 1)
	for _, c := range []struct {
		name  string
		seq   []string
		want  string // "" = no conclusion
		runs  int
		votes string
	}{
		{"agree early", []string{leak, leak, limit}, "memory_leak", 2, "memory_leak,memory_leak"},
		{"2 of 3", []string{leak, limit, leak}, "memory_leak", 3, "memory_leak,resource_limit_misconfiguration,memory_leak"},
		{"no majority", []string{leak, limit, `{"action":"give_up","reason":"x"}`}, "", 3, "memory_leak,resource_limit_misconfiguration,-"},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := &countingModel{replies: func(run int) string { return c.seq[run-1] }}
			d, s := newDiag(t, "INC-1999.json", m)
			r, err := (&Vote{D: d, K: 3}).Run(context.Background(), s)
			if err != nil {
				t.Fatal(err)
			}
			got := ""
			if r.Diagnosis.Conclusion != nil {
				got = r.Diagnosis.Conclusion.Category
			}
			if got != c.want || m.runs != c.runs || strings.Join(r.Votes, ",") != c.votes {
				t.Fatalf("got %q runs %d votes %v reason %s", got, m.runs, r.Votes, r.Diagnosis.Reason)
			}
			if c.want == "" && (!r.Diagnosis.ReportOnly || r.Diagnosis.Fix != nil || !strings.Contains(r.Diagnosis.Reason, "不一致")) {
				t.Fatalf("disagreement not report-only: %+v", r.Diagnosis)
			}
		})
	}
}

// A where value written into the category field is repaired to the category it stands for (protocol repair, kept
// in the run); a where field the model also gave wins; other invalid values and valid categories are untouched.
func TestCategoryFromWhereRepair(t *testing.T) {
	for _, c := range []struct {
		cat, where     string
		wantCat, wantW string
		ok             bool
	}{
		{"runtime_config", "", "crash_loop_bad_config", "runtime_config", true},
		{"startup_config", "", "crash_loop_bad_config", "startup_config", true},
		{"resources", "", "resource_limit_misconfiguration", "resources", true},
		{"probe", "", "probe_misconfiguration", "probe", true},
		{"scheduling", "", "scheduling_failure", "scheduling", true},
		{"image", "", "image_config_error", "image", true},
		{"runtime_config", "probe", "probe_misconfiguration", "probe", true},         // the where field wins
		{"runtime_config", "bogus", "crash_loop_bad_config", "runtime_config", true}, // an invalid where field does not
		{"runtime_config", "dependency", "", "", false},                              // the where field has no single category
		{"dependency", "", "", "", false},                                            // a where without a single category
		{"cosmic_rays", "", "", "", false},                                           // not a where value
		{"crash_loop_bad_config", "runtime_config", "", "", false},                   // already valid
		{"runtime_config_value", "", "", "", false},                                  // a valid new name
	} {
		cat, w, ok := categoryFromWhere(c.cat, c.where)
		if ok != c.ok || cat != c.wantCat || w != c.wantW {
			t.Errorf("categoryFromWhere(%q,%q) = %q %q %v", c.cat, c.where, cat, w, ok)
		}
	}
	// end to end: the conclusion is accepted with the repaired category, and the repair is recorded
	slip := strings.Replace(concludeLeak, `"category":"memory_leak"`, `"category":"resources"`, 1)
	r, _ := run(t, "INC-1999.json", scripted(slip))
	if c := r.Diagnosis.Conclusion; c == nil || c.Category != "resource_limit_misconfiguration" || c.Where != "resources" || len(r.Repairs) != 1 {
		t.Fatalf("repair: %+v repairs=%v reason=%s", r.Diagnosis.Conclusion, r.Repairs, r.Diagnosis.Reason)
	}
	r, _ = run(t, "INC-1999.json", scripted(concludeLeak))
	if r.Diagnosis.Conclusion == nil || r.Diagnosis.Conclusion.Category != "memory_leak" || len(r.Repairs) != 0 {
		t.Fatalf("valid category: %+v %v", r.Diagnosis.Conclusion, r.Repairs)
	}
}

// A category outside the vocabulary on a hypothesis that holds is a naming slip: one turn to restate it, even when it
// came on the last turn; the slip on a hypothesis whose claims fail is not repaired (the claims still block).
func TestVocabSlipRestateTurn(t *testing.T) {
	unk := strings.Replace(concludeLeak, `"category":"memory_leak"`, `"category":"heap_leak_in_cache"`, 1)
	d, s := newDiag(t, "INC-1999.json", scripted(queryHeap, unk, concludeLeak))
	d.MaxTurns = 2
	r, err := d.Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if r.Diagnosis.Conclusion == nil || r.Diagnosis.Conclusion.Category != "memory_leak" || r.Turns != 3 {
		t.Fatalf("restated category not accepted: %+v turns=%d reason=%s", r.Diagnosis.Conclusion, r.Turns, r.Diagnosis.Reason)
	}
	if len(r.Repairs) != 1 || !strings.Contains(r.Repairs[0], "heap_leak_in_cache") {
		t.Errorf("repairs = %q", r.Repairs)
	}
	// only once
	d, s = newDiag(t, "INC-1999.json", scripted(unk, unk, unk, unk))
	d.MaxTurns = 2
	r, _ = d.Run(context.Background(), s)
	if r.Diagnosis.Conclusion != nil || r.Turns != 2 || !strings.Contains(r.Diagnosis.Reason, "vocabulary") {
		t.Fatalf("second slip: %+v turns=%d", r.Diagnosis.Conclusion, r.Turns)
	}
	// claims that fail: no restate turn
	bad := strings.Replace(unk, `"expect":"> 3e8"`, `"expect":"> 3e12"`, 1)
	d, s = newDiag(t, "INC-1999.json", scripted(bad, concludeLeak))
	d.MaxTurns = 1
	r, _ = d.Run(context.Background(), s)
	if r.Diagnosis.Conclusion != nil || len(r.Repairs) != 0 {
		t.Fatalf("false claims got a restate turn: %+v repairs=%q", r.Diagnosis.Conclusion, r.Repairs)
	}
}
