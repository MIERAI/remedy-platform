package regress

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
)

func TestRedactZooManifest(t *testing.T) {
	b, err := os.ReadFile("../../e2e/zoo/gitops/storefront/base/postgres.yaml")
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	r := RedactText(s)
	if strings.Contains(r, "zoo-only-password") {
		t.Fatalf("password left:\n%s", r)
	}
	if RedactText(r) != r {
		t.Fatal("not idempotent")
	}
	for _, keep := range []string{"kind: Deployment", "POSTGRES_USER, value: app", "readinessProbe: { exec: { command: [pg_isready, -U, app] }", "claimName: postgres-data"} {
		if !strings.Contains(r, keep) {
			t.Errorf("lost %q", keep)
		}
	}
	// the web manifest references the secret by name only: unchanged
	b, _ = os.ReadFile("../../e2e/zoo/gitops/storefront/base/web.yaml")
	if RedactText(string(b)) != string(b) {
		t.Error("web.yaml changed")
	}
}

func TestRedactPatterns(t *testing.T) {
	cases := map[string]string{
		"- name: API_TOKEN\n  value: abcdef":                                     "abcdef",
		`{ name: DB_PASSWORD, value: "hunter2" }`:                                "hunter2",
		"password: hunter2":                                                      "hunter2",
		"url: postgres://u:pa55@h:5432/x":                                        "pa55",
		"Authorization: Bearer abcdefghijklmnopqrstuvwxyz123456":                 "abcdefghijklmnopqrstuvwxyz",
		"key ghp_abcdefghijklmnopqrstuvwxyz0123":                                 "ghp_",
		"kind: Secret\ndata:\n  tls.key: c2VjcmV0c2VjcmV0\n  other: eA==":        "c2VjcmV0",
		"-----BEGIN RSA PRIVATE KEY-----\nMIIEow\n-----END RSA PRIVATE KEY-----": "MIIEow",
	}
	for in, gone := range cases {
		out := RedactText(in)
		if strings.Contains(out, gone) {
			t.Errorf("%q → %q still has %q", in, out, gone)
		}
		if RedactText(out) != out {
			t.Errorf("%q not idempotent", in)
		}
	}
	for _, keep := range []string{"POSTGRES_PASSWORD: (literal, hidden)", "valueFrom: { secretKeyRef: { name: x, key: uri } }", "restarts = 3"} {
		if RedactText(keep) != keep {
			t.Errorf("%q changed to %q", keep, RedactText(keep))
		}
	}
}

func fixture() Fixture {
	return Fixture{Schema: Schema, ID: "inc-1", DataClass: DataSynthetic, Gitops: map[string]string{"a/app.yaml": "name: a\n"},
		Incidents: []Incident{{ID: "inc-1", Symptom: contract.Symptom{Kind: "crash-loop", Target: contract.Target{Name: "api"}}}},
		Label:     &Label{Status: StatusPending}}
}

func TestValidate(t *testing.T) {
	f := fixture()
	if err := f.Validate(); err != nil {
		t.Fatal(err)
	}
	if f.Scored() {
		t.Error("pending fixture is scored")
	}
	f.DataClass = "company"
	if err := f.Validate(); err == nil {
		t.Error("company data accepted")
	}
	f = fixture()
	f.Label = &Label{Status: StatusLabeled, Source: "model"}
	f.Expect = &Expect{Category: "x"}
	if err := f.Validate(); err == nil {
		t.Error("a model label accepted")
	}
	f.Label.Source = SourceHuman
	if err := f.Validate(); err != nil || !f.Scored() {
		t.Fatalf("human label: %v", err)
	}
	f.Gitops["a/secret.yaml"] = "password: hunter2"
	if err := f.Validate(); err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("secret: %v", err)
	}
	dir := t.TempDir()
	if _, err := Write(dir, f); err != nil { // Write redacts first
		t.Fatal(err)
	}
	g, _ := Read(filepath.Join(dir, "inc-1.json"))
	if strings.Contains(g.Gitops["a/secret.yaml"], "hunter2") {
		t.Error("written with the secret")
	}
}

func merged() *port.PR {
	t := time.Now()
	return &port.PR{ID: "b", Branch: "b", MergedAt: &t}
}

func TestVerified(t *testing.T) {
	now := time.Now()
	base := port.Incident{ID: "inc-1", State: "resolved", Symptom: contract.Symptom{Target: contract.Target{Name: "worker"}},
		PR: merged(), Outcome: &contract.Outcome{State: contract.OutcomeResolved, Category: "resource_limit_misconfiguration", Op: "gitops/set-resources", PR: "b",
			Verified: []string{contract.VerifiedSymptom, contract.VerifiedTrigger, contract.VerifiedHealth}}}
	e, l, why := Verified(base, now)
	if e == nil || l.Source != SourceVerified || e.Fix != "gitops/set-resources" || e.Outcome != "resolved" || e.Workload != "worker" || len(l.Checks) != 3 {
		t.Fatalf("%+v %+v %s", e, l, why)
	}
	// symptom (and trigger) clearance alone is no answer: a wrong fix can clear a secondary alert (design §6.10)
	symptomOnly := base
	o := *base.Outcome
	o.Verified = []string{contract.VerifiedSymptom, contract.VerifiedTrigger}
	symptomOnly.Outcome = &o
	if e, _, why := Verified(symptomOnly, now); e != nil || !strings.Contains(why, "只看了症状") {
		t.Errorf("symptom-only verification labeled: %+v %s", e, why)
	}
	// older labels without recorded checks need a re-check and are not scored
	f := Fixture{ID: "x", Expect: e, Label: &Label{Status: StatusLabeled, Source: SourceVerified}}
	if !f.NeedsRecheck() || f.Scored() {
		t.Error("an unchecked verified-resolved label is scored")
	}
	f.Label.Checks = []string{contract.VerifiedCause}
	f.Expect = &Expect{Category: "c"}
	if f.NeedsRecheck() || !f.Scored() {
		t.Error("a cause-checked label needs a re-check")
	}
	noPR := base
	noPR.PR = nil
	if e, _, _ := Verified(noPR, now); e != nil {
		t.Error("resolved without a merged PR")
	}
	mit := base
	mit.Tried = []contract.PreviousFix{{Track: contract.TrackMitigation, Outcome: "mitigated"}}
	if e, _, _ := Verified(mit, now); e != nil {
		t.Error("resolved after a mitigation")
	}
	ro := base
	ro.Outcome = &contract.Outcome{State: contract.OutcomeReportOnly, Category: "x"}
	if e, _, _ := Verified(ro, now); e != nil {
		t.Error("report-only")
	}
}

func TestFromHuman(t *testing.T) {
	now := time.Now()
	e, l, ok := FromHuman(contract.Outcome{Human: "correct", Category: "db_latency", State: contract.OutcomeNoFix}, "web", now)
	if !ok || e.Category != "db_latency" || e.Fix != "none" || e.Outcome != "no-fix" || l.Source != SourceHuman {
		t.Fatalf("%+v %+v", e, l)
	}
	e, _, ok = FromHuman(contract.Outcome{Human: "incorrect", Category: "crash_loop_bad_config", Actual: "probe_misconfiguration"}, "api", now)
	if !ok || e.Category != "probe_misconfiguration" || e.Fix != "" || e.Outcome != "" {
		t.Fatalf("%+v", e)
	}
	if _, _, ok := FromHuman(contract.Outcome{Human: "unknown", Category: "x"}, "", now); ok {
		t.Error("unknown label used")
	}
	if _, _, ok := FromHuman(contract.Outcome{Human: "incorrect", Category: "x"}, "", now); ok {
		t.Error("incorrect without actual used")
	}
}

type copyForge struct{ src string }

func (c copyForge) Checkout(_ context.Context, repo string) (string, error) {
	dst, err := os.MkdirTemp("", "regress-test-")
	if err != nil {
		return "", err
	}
	return dst, exec.Command("cp", "-R", c.src+"/.", dst).Run()
}

func TestCapturerBeginFinish(t *testing.T) {
	dir := t.TempDir()
	c := &Capturer{Dir: dir, DataClass: DataSynthetic, Instance: "zoo", Forge: copyForge{"../../e2e/zoo/gitops"}}
	sy := contract.Symptom{Kind: "crash-loop", Fingerprint: "f", Target: contract.Target{Kind: "k8s-workload", Namespace: "storefront-zoo", Name: "worker", Repo: "/somewhere"},
		Annotations: map[string]string{"remedy.workload_spec": "container worker:\n  env:\n    DATABASE_URL: from {secretKeyRef: {key: uri, name: postgres-app}}\n"}}
	at := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	if err := c.Begin(context.Background(), "inc-a", sy, at); err != nil {
		t.Fatal(err)
	}
	v := 3.0
	inc := port.Incident{ID: "inc-a", State: "report-only", Symptom: sy,
		Diagnosis: &contract.Diagnosis{By: "ai", At: at, Conclusion: &contract.Conclusion{Category: "crash_loop_bad_config", Layer: contract.L1Config},
			Hypotheses: []contract.Hypothesis{{Claims: []contract.Claim{{Evidence: contract.Evidence{Source: "prometheus", Query: "restarts", Value: &v}}}}}},
		Outcome: &contract.Outcome{State: contract.OutcomeReportOnly, Category: "crash_loop_bad_config"}}
	p, err := c.Finish(context.Background(), inc)
	if err != nil {
		t.Fatal(err)
	}
	f, err := Read(p)
	if err != nil {
		t.Fatal(err)
	}
	if f.Scored() || f.Label.Status != StatusPending || f.Expect != nil {
		t.Fatalf("a model diagnosis became a label: %+v %+v", f.Label, f.Expect)
	}
	if f.Gitops["storefront/app.yaml"] == "" || f.Gitops["storefront/base/worker.yaml"] == "" {
		t.Fatalf("tree: %d files", len(f.Gitops))
	}
	if strings.Contains(f.Gitops["storefront/base/postgres.yaml"], "zoo-only-password") {
		t.Fatal("secret in the tree")
	}
	if f.Incidents[0].Symptom.Target.Repo != "" || f.Incidents[0].Recorded["restarts"].Value == nil || !f.Incidents[0].EvalAt.Equal(at) {
		t.Fatalf("incident %+v", f.Incidents[0])
	}
	if _, err := os.Stat(c.openPath("inc-a")); !os.IsNotExist(err) {
		t.Error("open snapshot left")
	}
	// a human labels it; a later close keeps the human label
	if _, err := SetLabel(p, Expect{Category: "probe_misconfiguration", Fix: "gitops/set-probe", Outcome: "resolved"}, "zaiqi", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Finish(context.Background(), inc); err != nil {
		t.Fatal(err)
	}
	f, _ = Read(p)
	if !f.Scored() || f.Label.Source != SourceHuman || f.Expect.Category != "probe_misconfiguration" || f.Expect.Workload != "worker" {
		t.Fatalf("human label lost: %+v %+v", f.Label, f.Expect)
	}
}
