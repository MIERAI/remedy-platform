package learn

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/forge/localgit"
	"github.com/MIERAI/remedy-platform/internal/ledger"
	"github.com/MIERAI/remedy-platform/internal/rule"
)

const gatedRule = `{"schema":"rule/v1","id":"pod-scheduling-gated","category":"scheduling_failure","when":{"target_kind":["k8s-workload"]},
 "evidence":[{"name":"pending","source":"literal","query":"$label_remedy_k8s_pending"}],
 "match":"pending >= 1 && label.remedy_k8s_blocked_reason == \"scheduling_gated\"","cause":"pod 带着调度门，一直不被调度","layer":"L1",
 "fix":null,"manual":"去掉 pod 模板里的 schedulingGates","priority":10}`

func factSymptom(name string, labels map[string]string) contract.Symptom {
	l := map[string]string{"alertname": "PodNotReady"}
	for k, v := range labels {
		l[k] = v
	}
	return contract.Symptom{Schema: contract.SchemaSymptom, ID: "s-" + name, Kind: "pod-not-ready", Labels: l,
		Target: contract.Target{Kind: "k8s-workload", Namespace: "zoo", Name: name}}
}

// factLedger: three gated workloads fixed with the cause verified, one cpu case, one unverified case of the same
// category (truth unknown), one not admitted by the data rule. Cases carry the recorded symptom only.
func factLedger(t *testing.T) string {
	repo := t.TempDir()
	gitRun(t, repo, "init", "-q", "-b", "main")
	l := DirLedger{Dir: repo}
	at := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	gated := map[string]string{"remedy_k8s_pending": "2", "remedy_k8s_blocked_reason": "scheduling_gated"}
	add := func(id, cat, human string, fixed bool, s contract.Symptom) {
		o := contract.Outcome{Schema: contract.SchemaOutcome, Incident: id, Category: cat, Layer: contract.L1Config, By: "ai", State: "report-only", Human: human, At: at}
		if fixed {
			o.State, o.Verified = contract.OutcomeResolved, []string{contract.VerifiedSymptom, contract.VerifiedCause}
		}
		c := &contract.Case{Schema: contract.SchemaCase, ID: id, Symptom: s, Expect: contract.CaseExpect{Category: cat}}
		if _, err := l.RecordOutcome(context.Background(), o, c); err != nil {
			t.Fatal(err)
		}
	}
	add("INC-1201", "scheduling_failure", "correct", true, factSymptom("api", gated))
	add("INC-1202", "scheduling_failure", "correct", true, factSymptom("web", gated))
	add("INC-1203", "scheduling_failure", "correct", true, factSymptom("worker", gated))
	add("INC-1204", "cpu_saturation", "correct", true, factSymptom("api", map[string]string{"remedy_k8s_pending": "0"}))
	add("INC-1205", "scheduling_failure", "", false, factSymptom("web", gated))
	add("INC-0206", "scheduling_failure", "correct", true, factSymptom("api", gated))
	gitRun(t, repo, "add", "-A")
	gitRun(t, repo, "commit", "-q", "-m", "outcomes")
	return repo
}

// Symptom evidence: drafted from the recorded symptoms, validated without bundles, screened, proposed as a shadow
// entry whose shipped cases replay offline.
func TestLearnSymptomFacts(t *testing.T) {
	ctx := context.Background()
	repo := factLedger(t)
	forge := localgit.New()
	data, err := LoadFromForge(ctx, forge, repo)
	if err != nil {
		t.Fatal(err)
	}
	set, _ := rule.NewSet(nil)
	m := &fakeModel{replies: []string{gatedRule}}
	props, _, err := Run(ctx, Config{Data: data, Rules: set, Dataset: "/nonexistent", Model: m, Evidence: EvidenceSymptom,
		VerifiedOnly: true, MinCases: 3, Proposer: ForgeProposer{forge, repo}})
	if err != nil {
		t.Fatal(err)
	}
	if len(props) != 1 || !props[0].Valid || props[0].Rejected || props[0].PR == nil {
		t.Fatalf("%+v", props)
	}
	p := props[0]
	if strings.Join(p.Cases, ",") != "INC-1201,INC-1202,INC-1203" {
		t.Errorf("cases %v", p.Cases)
	}
	rows := map[string]Row{}
	for _, r := range p.Table {
		rows[r.Case] = r
	}
	if _, ok := rows["INC-0206"]; ok || len(rows) != 5 {
		t.Errorf("data rule / pool: %+v", rows)
	}
	if r := rows["INC-1205"]; !r.OK || !r.Matched || !strings.Contains(r.Note, "不计") {
		t.Errorf("unknown truth, same category: %+v", r)
	}
	if r := rows["INC-1204"]; !r.OK || r.Matched {
		t.Errorf("other category: %+v", r)
	}
	pr := m.prompts[0]
	if !strings.Contains(pr, "remedy_k8s_blocked_reason=scheduling_gated") || strings.Contains(pr, "metric:") ||
		!strings.Contains(pr, "### INC-1204") || strings.Contains(pr, "### INC-1205") || strings.Contains(pr, "INC-0206") {
		t.Errorf("prompt:\n%s", pr)
	}
	if p.Screen == nil || !p.Screen.Pass || p.Screen.Signatures != 3 {
		t.Errorf("screen %+v", p.Screen)
	}
	out, _ := exec.Command("git", "-C", repo, "show", p.Branch+":rules/pod-scheduling-gated.yaml").CombinedOutput()
	if _, err := rule.Parse(out, "branch"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	files, _ := exec.Command("git", "-C", repo, "ls-tree", "-r", "--name-only", p.Branch).CombinedOutput()
	if !strings.Contains(string(files), "cases/scheduling_failure/pod-scheduling-gated-inc-1201.json") {
		t.Errorf("shipped cases: %s", files)
	}
}

// Only the platform's facts: no other source, no alert label, no computed label key.
func TestFactProblems(t *testing.T) {
	bad := map[string]string{
		"bundle source": `{"schema":"rule/v1","id":"x","category":"scheduling_failure","when":{},
		 "evidence":[{"name":"r","source":"bundle","query":"k8s:restart_count"}],"match":"r >= 1","cause":"x","layer":"L1"}`,
		"alert label literal": `{"schema":"rule/v1","id":"x","category":"scheduling_failure","when":{},
		 "evidence":[{"name":"r","source":"literal","query":"$label_severity"}],"match":"r >= 1","cause":"x","layer":"L1"}`,
		"alert label in match": `{"schema":"rule/v1","id":"x","category":"scheduling_failure","when":{},
		 "evidence":[{"name":"p","source":"literal","query":"$label_remedy_k8s_pending"}],"match":"p >= 1 && label.alertname == \"PodNotReady\"","cause":"x","layer":"L1"}`,
		"computed key": `{"schema":"rule/v1","id":"x","category":"scheduling_failure","when":{},
		 "evidence":[{"name":"p","source":"literal","query":"$label_remedy_k8s_pending"}],"match":"p >= 1 && label[\"remedy_\" + \"k8s_blocked\"] == \"1\"","cause":"x","layer":"L1"}`,
	}
	for name, js := range bad {
		r := mustRule(js)
		if len(factProblems(&r)) == 0 {
			t.Errorf("%s: accepted", name)
		}
	}
	r := mustRule(gatedRule)
	if ps := factProblems(&r); len(ps) != 0 {
		t.Errorf("good rule: %v", ps)
	}
}

// An unknown evidence kind is an error, not a silent fallback.
func TestUnknownEvidenceKind(t *testing.T) {
	set, _ := rule.NewSet(nil)
	if _, _, err := Run(context.Background(), Config{Data: &Data{}, Rules: set, Evidence: "logs", Model: &fakeModel{replies: []string{good}}}); err == nil {
		t.Fatal("no error")
	}
}

// Without a human label: only with VerifiedOnly, only verified cases, never one labeled incorrect; the PR says so.
func TestLearnWithoutHumanLabel(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	gitRun(t, repo, "init", "-q", "-b", "main")
	l := DirLedger{Dir: repo}
	at := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	gated := map[string]string{"remedy_k8s_pending": "1", "remedy_k8s_blocked_reason": "scheduling_gated"}
	add := func(id, human string, fixed bool, name string) {
		o := contract.Outcome{Schema: contract.SchemaOutcome, Incident: id, Category: "scheduling_failure", Layer: contract.L1Config, By: "ai", State: "report-only", Human: human, At: at}
		if fixed {
			o.State, o.Verified = contract.OutcomeResolved, []string{contract.VerifiedSymptom, contract.VerifiedCause}
		}
		if _, err := l.RecordOutcome(ctx, o, &contract.Case{Schema: contract.SchemaCase, ID: id, Symptom: factSymptom(name, gated)}); err != nil {
			t.Fatal(err)
		}
	}
	add("INC-1301", "", true, "api")
	add("INC-1302", "", true, "web")
	add("INC-1303", "incorrect", true, "worker") // a label says wrong: never counts
	add("INC-1304", "", false, "api")            // not verified
	o := contract.Outcome{Schema: contract.SchemaOutcome, Incident: "INC-1305", Category: "cpu_saturation", Layer: contract.L1Config, By: "rule", State: contract.OutcomeResolved,
		Verified: []string{contract.VerifiedSymptom, contract.VerifiedCause}, At: at}
	if _, err := l.RecordOutcome(ctx, o, &contract.Case{Schema: contract.SchemaCase, ID: "INC-1305", Symptom: factSymptom("web", nil)}); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "add", "-A")
	gitRun(t, repo, "commit", "-q", "-m", "outcomes")
	forge := localgit.New()
	set, _ := rule.NewSet(nil)
	run := func(verified, noLabel bool) ([]Proposal, error) {
		data, err := LoadFromForge(ctx, forge, repo)
		if err != nil {
			t.Fatal(err)
		}
		props, _, err := Run(ctx, Config{Data: data, Rules: set, Model: &fakeModel{replies: []string{gatedRule}}, Evidence: EvidenceSymptom,
			VerifiedOnly: verified, WithoutHumanLabel: noLabel, MinCases: 2, Proposer: ForgeProposer{forge, repo}})
		return props, err
	}
	if props, err := run(true, false); err != nil || len(props) != 0 {
		t.Fatalf("off: %+v %v", props, err)
	}
	if _, err := run(false, true); err == nil {
		t.Fatal("without VerifiedOnly: no error")
	}
	props, err := run(true, true)
	if err != nil || len(props) != 1 || !props[0].Valid || props[0].PR == nil {
		t.Fatalf("on: %+v %v", props, err)
	}
	p := props[0]
	if strings.Join(p.Cases, ",") != "INC-1301,INC-1302" || strings.Join(p.Unlabeled, ",") != "INC-1301,INC-1302" ||
		!strings.Contains(p.PRBody, "没有人工标注") {
		t.Fatalf("%+v\n%s", p, p.PRBody)
	}
	out, _ := exec.Command("git", "-C", repo, "show", p.Branch+":cases/scheduling_failure/pod-scheduling-gated-inc-1301.json").CombinedOutput()
	if !strings.Contains(string(out), "没有人工标注") {
		t.Errorf("replay case note: %s", out)
	}
}

// Admission by data class: a zoo case (not INC-1*) is dropped by default and admitted when its recorded class is
// admitted; another class stays out; bundle evidence refuses the option; unknown classes are an error.
func TestAdmitDataClass(t *testing.T) {
	ctx := context.Background()
	gated := map[string]string{"remedy_k8s_pending": "1", "remedy_k8s_blocked_reason": "scheduling_gated"}
	mk := func() *Data {
		d := &Data{Cases: map[string]*contract.Case{}}
		at := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
		for i, name := range []string{"api", "web", "worker"} {
			id := fmt.Sprintf("inc-20261216-00000%d", i)
			s := factSymptom(name, gated)
			class := "synthetic"
			if name == "worker" {
				class = "production"
			}
			s.Annotations = map[string]string{ledger.AnnotationDataClass: class}
			d.Cases[id] = &contract.Case{Schema: contract.SchemaCase, ID: id, Symptom: s}
			d.Outcomes = append(d.Outcomes, contract.Outcome{Incident: id, Category: "scheduling_failure", By: "ai", State: contract.OutcomeResolved,
				Verified: []string{contract.VerifiedSymptom, contract.VerifiedCause}, At: at})
		}
		return d
	}
	set, _ := rule.NewSet(nil)
	cfg := func(d *Data, admit ...string) Config {
		return Config{Data: d, Rules: set, Model: &fakeModel{replies: []string{gatedRule}}, Evidence: EvidenceSymptom, VerifiedOnly: true,
			WithoutHumanLabel: true, MinCases: 2, AdmitDataClasses: admit}
	}
	d := mk()
	if props, _, err := Run(ctx, cfg(d)); err != nil || len(props) != 0 || len(d.Cases) != 0 {
		t.Fatalf("default: %+v %v %d", props, err, len(d.Cases))
	}
	d = mk()
	props, _, err := Run(ctx, cfg(d, "synthetic"))
	if err != nil || len(props) != 1 || strings.Join(props[0].Cases, ",") != "inc-20261216-000000,inc-20261216-000001" || len(d.Cases) != 2 {
		t.Fatalf("synthetic: %+v %v %v", props, err, d.Cases)
	}
	if _, _, err := Run(ctx, cfg(mk(), "zoo")); err == nil {
		t.Error("unknown class accepted")
	}
	c := cfg(mk(), "synthetic")
	c.Evidence = EvidenceBundle
	if _, _, err := Run(ctx, c); err == nil {
		t.Error("bundle evidence accepted admission by class")
	}
}

const unschedRule = `{"schema":"rule/v1","id":"existing-unsched","category":"scheduling_failure","when":{"target_kind":["k8s-workload"]},
 "evidence":[{"name":"pending","source":"literal","query":"$label_remedy_k8s_pending"}],
 "match":"pending >= 1 && label.remedy_k8s_blocked_reason == \"%s\"","cause":"x","layer":"L1","fix":null,"manual":"x","priority":10}`

// Coverage by firing (VerifiedOnly): a rule of the same category that fires on none of the cases does not cover them;
// one that fires on all covers the category; one that fires on some takes those cases out. Without VerifiedOnly the
// category check is as before.
func TestCoverageByFiring(t *testing.T) {
	ctx := context.Background()
	repo := factLedger(t)
	forge := localgit.New()
	run := func(reason string, verified bool) ([]Proposal, []string) {
		data, err := LoadFromForge(ctx, forge, repo)
		if err != nil {
			t.Fatal(err)
		}
		c, err := rule.Compile(mustRule(fmt.Sprintf(unschedRule, reason)))
		if err != nil {
			t.Fatal(err)
		}
		set, _ := rule.NewSet([]*rule.Compiled{c})
		props, notes, err := Run(ctx, Config{Data: data, Rules: set, Model: &fakeModel{replies: []string{gatedRule}}, Evidence: EvidenceSymptom,
			VerifiedOnly: verified, MinCases: 3})
		if err != nil {
			t.Fatal(err)
		}
		return props, notes
	}
	// fires on none: drafted
	props, notes := run("unschedulable", true)
	if len(props) != 1 || !props[0].Valid || !strings.Contains(strings.Join(notes, " "), "都没有命中，不算覆盖") {
		t.Fatalf("none: %+v %v", props, notes)
	}
	// fires on all: covered
	props, notes = run("scheduling_gated", true)
	if len(props) != 0 || !strings.Contains(strings.Join(notes, " "), "在全部 3 个案例上命中") {
		t.Fatalf("all: %+v %v", props, notes)
	}
	// without VerifiedOnly: the category check, as before
	props, notes = run("unschedulable", false)
	if len(props) != 0 || !strings.Contains(strings.Join(notes, " "), "已有规则 existing-unsched 覆盖，跳过") {
		t.Fatalf("old check: %+v %v", props, notes)
	}
	// fires on some: those leave the candidate
	d := &Data{Cases: map[string]*contract.Case{}}
	for _, id := range []string{"a", "b", "c", "d"} {
		d.Cases[id] = &contract.Case{ID: id}
		d.Outcomes = append(d.Outcomes, contract.Outcome{Incident: id, Category: "scheduling_failure", By: "ai", Human: "correct",
			State: contract.OutcomeResolved, Verified: []string{contract.VerifiedCause}})
	}
	c, _ := rule.Compile(mustRule(fmt.Sprintf(unschedRule, "x")))
	set, _ := rule.NewSet([]*rule.Compiled{c})
	fires := func(id, _ string) string {
		if id == "a" {
			return "existing-unsched"
		}
		return ""
	}
	cands, notes := candidates(d, set, 3, true, false, fires)
	if len(cands) != 1 || strings.Join(cands[0].Cases, ",") != "b,c,d" || !strings.Contains(strings.Join(notes, " "), "在 1 个案例上命中（a）") {
		t.Fatalf("some: %+v %v", cands, notes)
	}
	if cands, _ := candidates(d, set, 4, true, false, fires); len(cands) != 0 {
		t.Fatalf("some, min 4: %+v", cands)
	}
}
