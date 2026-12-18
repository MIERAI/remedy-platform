package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/context/workloadspec"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/forge/localgit"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/server"
)

// The evidence merger needs no key and refuses one; the error rate needs careful and a percentage.
func TestEvidenceMergerKnobs(t *testing.T) {
	cfg := zooTemplate(t, t.TempDir())
	base := map[string]string{"ZOO_GATE_COLDSTART": "on", "ZOO_REVERT_ONLY_CAUSE": "on", "ZOO_LEDGER_LABEL": "off"}
	with := func(kv ...string) map[string]string {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	for name, e := range map[string]map[string]string{
		"evidence":          with("ZOO_COLDSTART_MERGER", "evidence"),
		"careful 10%":       with("ZOO_COLDSTART_MERGER", "careful", "ZOO_COLDSTART_KEY", "k.tsv", "ZOO_COLDSTART_MERGER_ERROR", "10"),
		"careful 2.5% seed": with("ZOO_COLDSTART_MERGER", "careful", "ZOO_COLDSTART_KEY", "k.tsv", "ZOO_COLDSTART_MERGER_ERROR", "2.5%", "ZOO_COLDSTART_MERGER_SEED", "7"),
		"careful unchanged": with("ZOO_COLDSTART_MERGER", "careful", "ZOO_COLDSTART_KEY", "k.tsv"),
	} {
		if _, err := coldStartOn(cfg, env(e)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, e := range map[string]map[string]string{
		"evidence with key":    with("ZOO_COLDSTART_MERGER", "evidence", "ZOO_COLDSTART_KEY", "k.tsv"),
		"evidence with labels": {"ZOO_GATE_COLDSTART": "on", "ZOO_REVERT_ONLY_CAUSE": "on", "ZOO_COLDSTART_MERGER": "evidence"},
		"error with all":       with("ZOO_COLDSTART_MERGER", "all", "ZOO_COLDSTART_KEY", "k.tsv", "ZOO_COLDSTART_MERGER_ERROR", "10"),
		"error with evidence":  with("ZOO_COLDSTART_MERGER", "evidence", "ZOO_COLDSTART_MERGER_ERROR", "10"),
		"error without merger": with("ZOO_COLDSTART_MERGER_ERROR", "10"),
		"error over 100":       with("ZOO_COLDSTART_MERGER", "careful", "ZOO_COLDSTART_KEY", "k.tsv", "ZOO_COLDSTART_MERGER_ERROR", "120"),
		"error not a number":   with("ZOO_COLDSTART_MERGER", "careful", "ZOO_COLDSTART_KEY", "k.tsv", "ZOO_COLDSTART_MERGER_ERROR", "ten"),
	} {
		if _, err := coldStartOn(cfg, env(e)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// the evidence merger never loads the key, even if one were named
	if k, err := loadMergeKey(env(map[string]string{"ZOO_COLDSTART_MERGER": "evidence", "ZOO_COLDSTART_KEY": "/nonexistent"}), "", nil); k != nil || err != nil {
		t.Errorf("evidence loaded a key: %v %v", k, err)
	}
}

func TestParseReview(t *testing.T) {
	for in, want := range map[string]reviewAnswer{
		`{"decision":"merge","verdict":"ok","reason":"fits"}`:                                           {"merge", "ok", "fits"},
		"Sure.\n```json\n{\"decision\": \"close\", \"verdict\": \"wrong_fix\", \"reason\": \"x\"}\n```": {"close", "wrong_fix", "x"},
		`{"decision":"MERGE","verdict":"unsure","reason":"a\n  b"}`:                                     {"merge", "ok", "a b"},
		`{"decision":"close","verdict":"ok","reason":""}`:                                               {"close", "unsure", ""},
		`{"decision":"close","verdict":"wrong_diagnosis","reason":"r"}`:                                 {"close", "wrong_diagnosis", "r"},
	} {
		got, err := parseReview(in)
		if err != nil || got != want {
			t.Errorf("%q: %+v %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "merge it", `{"decision":"maybe"}`, `{"decision":`} {
		if _, err := parseReview(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// Only the verdict decides whether a close is a "wrong" label: the reviewer's own words are scrubbed.
func TestReviewDecision(t *testing.T) {
	m, reason, note := reviewDecision(reviewAnswer{"merge", "ok", "evidence fits"})
	if !m || reason != "" || !strings.Contains(note, "evidence fits") {
		t.Errorf("merge: %v %q %q", m, reason, note)
	}
	for v, wrong := range map[string]bool{"wrong_diagnosis": true, "wrong_fix": true, "unsure": false} {
		m, reason, _ := reviewDecision(reviewAnswer{"close", v, "maybe a wrong diagnosis, 诊断错? Wrong Fix"})
		if m || server.RejectedAsWrong(reason) != wrong {
			t.Errorf("%s: merge %v, reason %q (wrong label %v)", v, m, reason, server.RejectedAsWrong(reason))
		}
	}
	for _, name := range []string{"zh", "ja", "en"} {
		lang, _ := i18n.Parse(name)
		for _, k := range []string{"zoo.coldstart.evidence-by", "zoo.coldstart.evidence-unsure", "zoo.coldstart.evidence-error"} {
			if txt := i18n.In(lang, k, "x"); server.RejectedAsWrong(txt) {
				t.Errorf("%s %s reads as a wrong label: %q", name, k, txt)
			}
		}
	}
}

func TestFlipDecision(t *testing.T) {
	var rec mergerRecord
	if m, r := flipDecision(&rec, 100, "0", "s", "remedy/b", true, ""); m || !server.RejectedAsWrong(r) || !rec.Flipped || rec.Careful != "merge" {
		t.Errorf("100%% flip of a merge: %v %q %+v", m, r, rec)
	}
	rec = mergerRecord{}
	if m, r := flipDecision(&rec, 100, "0", "s", "remedy/b", false, "诊断错: x"); !m || r != "" || !strings.Contains(rec.Note, "诊断错: x") {
		t.Errorf("100%% flip of a close: %v %q %+v", m, r, rec)
	}
	rec = mergerRecord{}
	if m, r := flipDecision(&rec, 0, "0", "s", "remedy/b", true, ""); !m || r != "" || rec.Flipped {
		t.Errorf("0%%: %v %q %+v", m, r, rec)
	}
	if errorDraw("0", "s", "remedy/b") != errorDraw("0", "s", "remedy/b") {
		t.Error("draw not deterministic")
	}
	n := 0
	for i := 0; i < 2000; i++ {
		if errorDraw("0", "s", "remedy/b-"+itoa(i)) < 10 {
			n++
		}
	}
	if n < 140 || n > 260 { // 10% of 2000 = 200
		t.Errorf("10%% draws hit %d of 2000", n)
	}
}

// The evidence merger reviews the PR text only (no scenario id, no key), closes with the reviewer's verdict, records
// the decision and remembers it for the spot check.
func TestReviewColdStartEvidence(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	ctx := context.Background()
	work, _ := filepath.EvalSymlinks(t.TempDir())
	repo := filepath.Join(work, "gitops")
	_ = os.MkdirAll(repo, 0o755)
	gitT(t, repo, "init", "-q", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "api.yaml"), []byte("imagePullPolicy: Always\n"), 0o644)
	gitT(t, repo, "add", "api.yaml")
	gitT(t, repo, "commit", "-qm", "api: always pull the image")
	f := localgit.New()
	wd, err := f.Checkout(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(wd, "api.yaml"), []byte("\n"), 0o644)
	branch := "remedy/image_config_error-api-1"
	if _, err := f.OpenDraft(ctx, repo, branch, "revert the pull policy", "## evidence\nwaiting_reason ImagePullBackOff = 1", wd); err != nil {
		t.Fatal(err)
	}
	_ = os.RemoveAll(wd)

	t.Setenv("ZOO_COLDSTART_MERGER", "evidence")
	t.Setenv("ZOO_COLDSTART_MERGER_ERROR", "")
	var gotArgv []string
	var gotIn string
	old := reviewerRun
	defer func() { reviewerRun = old }()
	reviewerRun = func(_ context.Context, argv []string, stdin string) (string, string, error) {
		gotArgv, gotIn = argv, stdin
		return `{"decision":"close","verdict":"wrong_diagnosis","reason":"the evidence only repeats the symptom"}`, "tokens prompt=1 out=1", nil
	}
	r := &runner{work: work, repo: "/repo", model: "m1", gitMu: &sync.Mutex{}}
	dir := t.TempDir()
	s := &Scenario{ID: "api-image-pull-always-secret-scenario-id"}
	inc := port.Incident{ID: "inc-1", PR: &port.PR{Branch: branch}, Diagnosis: &contract.Diagnosis{GateTier: contract.GateTierColdStart}}
	did, err := r.reviewColdStart(ctx, dir, s, inc)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(did, "closed: 诊断错") {
		t.Errorf("did = %q", did)
	}
	if strings.Contains(gotIn, s.ID) || strings.Contains(gotIn, branch) || !strings.Contains(gotIn, "ImagePullBackOff") || !strings.Contains(gotIn, "-imagePullPolicy: Always") {
		t.Errorf("reviewer input:\n%s", gotIn)
	}
	if len(gotArgv) != 6 || gotArgv[2] != "--model" || gotArgv[3] != "m1" || gotArgv[4] != "--system" || gotArgv[5] != evidenceReviewPrompt || !strings.HasSuffix(gotArgv[1], "eval/"+modelAdapter()) {
		t.Errorf("argv = %q", gotArgv)
	}
	m, err := f.Show(ctx, repo, branch)
	if err != nil || m.State != "closed" || !server.RejectedAsWrong(m.Reason) {
		t.Errorf("PR: %+v %v", m, err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "merger", strings.ReplaceAll(branch, "/", "_")+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var rec mergerRecord
	if err := json.Unmarshal(b, &rec); err != nil || rec.Mode != "evidence" || rec.Decision != "close" || rec.Verdict != "wrong_diagnosis" ||
		rec.Prompt != evidencePromptVersion || rec.InputSHA256 == "" || rec.Model != "m1" {
		t.Errorf("record: %+v %v", rec, err)
	}
	if merged, seen := mergerDecided("inc-1"); !seen || merged || !sameDecisionAudit() {
		t.Errorf("remembered: %v %v", merged, seen)
	}

	// a failed call or an unreadable answer: not merged, no wrong label, an error of the run
	reviewerRun = func(context.Context, []string, string) (string, string, error) { return "I think it is fine", "", nil }
	var rec2 mergerRecord
	merge, reason, err := r.reviewEvidence(ctx, port.Incident{PR: &port.PR{Branch: branch}}, &rec2)
	if merge || err == nil || server.RejectedAsWrong(reason) {
		t.Errorf("unreadable: %v %q %v", merge, reason, err)
	}
	reviewerRun = func(context.Context, []string, string) (string, string, error) {
		return `{"decision":"merge","verdict":"ok","reason":"cause and revert match"}`, "", nil
	}
	merge, reason, err = r.reviewEvidence(ctx, port.Incident{PR: &port.PR{Branch: branch}}, &rec2)
	if !merge || reason != "" || err != nil || !strings.Contains(rec2.Note, "cause and revert match") {
		t.Errorf("merge: %v %q %v %+v", merge, reason, err, rec2)
	}
}

// Lane residue (2026-12-17): a skipped reset commits the baseline marker too, so the previous scenario's commit on
// the lane is before the newest baseline and not a recent change of the next scenario.
func TestSkippedResetMarksBaseline(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	ctx := context.Background()
	work, _ := filepath.EvalSymlinks(t.TempDir())
	repo := filepath.Join(work, "gitops")
	_ = os.MkdirAll(repo, 0o755)
	gitT(t, repo, "init", "-q", "-b", "main")
	r := &runner{work: work, ns: "storefront-zoob", lane: lanes[1], gitMu: &sync.Mutex{}}
	if err := r.commitBaseline(ctx); err != nil { // the last full reset
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(repo, "api.yaml"), []byte("x\n"), 0o644)
	gitT(t, repo, "add", "api.yaml")
	gitT(t, repo, "commit", "-qm", "api: always pull the image") // the previous scenario
	time.Sleep(1100 * time.Millisecond)                          // commit times are seconds
	if err := r.commitBaseline(ctx); err != nil {                // the skipped reset (resetClean)
		t.Fatal(err)
	}
	out, err := r.git(ctx, "log", "-1", "--format=%ct")
	if err != nil {
		t.Fatal(err)
	}
	at, ok := workloadspec.BaselineAt(ctx, repo, r.ns, []string{gen2BaselineMarker}, time.Now().Add(time.Minute))
	if !ok || itoa(int(at.Unix())) != strings.TrimSpace(out) {
		t.Fatalf("baseline %v %v, head %s", at, ok, out)
	}
}
