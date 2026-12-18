package server

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/diagnose"
	"github.com/MIERAI/remedy-platform/internal/gate"
	"github.com/MIERAI/remedy-platform/internal/port"
)

const coldBase = labBase + "ai: {model: m, sources: [prometheus]}\nledger: {repo: /l}\nkube_state: {kubeconfig: /k}\nworkload_spec: true\n"

func TestColdStartConfig(t *testing.T) {
	for _, tc := range []struct{ body, err string }{
		{"gate: {cold_start: true}\naction_policy: {revert_only_cause: true}\n", ""},
		{"safety_policy: {version: remedy.policy/v1, revert_only_cause: true, accuracy_gate: {cold_start: true}}\n", ""},
		{"gate: {cold_start: true}\n", ""}, // revert_only_cause is on by default with workload_spec
		{"gate: {cold_start: true}\naction_policy: {revert_only_cause: false}\n", "action_policy.revert_only_cause"},
		{"lab: true\ndata_class: synthetic\ngate: {cold_start: true, lab_bypass: true}\naction_policy: {revert_only_cause: true}\n", "lab_bypass together"},
		{"gate: {cold_start: true}\naction_policy: {revert_only_cause: true}\nsafety_policy: {version: remedy.policy/v1, accuracy_gate: {cold_start: true}}\n", "same setting"},
	} {
		c, err := loadYAML(t, coldBase+tc.body)
		if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
			t.Errorf("%q: err = %v, want %q", tc.body, err, tc.err)
			continue
		}
		if err == nil && !c.Gate.ColdStart {
			t.Errorf("%q: cold start not on", tc.body)
		}
	}
	if _, err := loadYAML(t, labBase+"ledger: {repo: /l}\ngate: {cold_start: true}\naction_policy: {revert_only_cause: true}\nkube_state: {kubeconfig: /k}\nworkload_spec: true\n"); err == nil || !strings.Contains(err.Error(), "an ai section") {
		t.Errorf("no ai: %v", err)
	}
	// off: nothing is wrapped
	c, err := loadYAML(t, coldBase)
	if err != nil {
		t.Fatal(err)
	}
	g, d, l := diagnose.Gate(denyGate{}), port.Diagnoser(nilDiagnoser{}), port.Ledger(&fakeLedger{})
	if c.coldStartGate(g, okVerdict(gate.VerdictFew)) != g || c.gateTierDiagnoser(d) != d || c.gateLedger(l, newStore()) != l {
		t.Error("switch off: a wrapper was installed")
	}
	if a := c.accuracy(l); a.DataClass != "" || a.AuditVoid {
		t.Errorf("switch off: accuracy %+v", a)
	}
}

type nilDiagnoser struct{}

func (nilDiagnoser) Diagnose(context.Context, contract.Symptom) (contract.Diagnosis, error) {
	return contract.Diagnosis{}, nil
}

func okVerdict(v gate.Verdict) verdictFunc {
	return func(context.Context, string, contract.Layer, string, string) (gate.Verdict, string, error) {
		return v, "", nil
	}
}

// gatedDiagnoser: asks the gate the way the engine does and makes the conclusion report-only with its answer.
type gatedDiagnoser struct {
	g     diagnose.Gate
	d     contract.Diagnosis
	extra string // a reason added after the gate (another check made it report-only)
}

func (f gatedDiagnoser) Diagnose(ctx context.Context, _ contract.Symptom) (contract.Diagnosis, error) {
	d := f.d
	ok, why, err := f.g.(interface {
		AllowModel(context.Context, string, contract.Layer, string, string) (bool, string, error)
	}).AllowModel(ctx, d.Conclusion.Category, d.Conclusion.Layer, d.By, d.Model)
	if err != nil {
		return d, err
	}
	if !ok {
		d.ReportOnly, d.Reason = true, joinReasonCN(d.Reason, why)
	}
	if f.extra != "" {
		d.ReportOnly, d.Reason = true, joinReasonCN(d.Reason, f.extra)
	}
	return d, nil
}

func revertDiag() contract.Diagnosis {
	return contract.Diagnosis{By: "ai", Model: "m1", Reason: "conclusion checked",
		Conclusion: &contract.Conclusion{Category: "image_pull_failure", Layer: contract.L1Config},
		Fix:        &contract.FixSpec{Plugin: "gitops", Op: "revert-change"}}
}

func commitSymptom() contract.Symptom {
	// the facts are target labels (as recentchange / workloadspec set them); symptom labels are the alert's own
	return contract.Symptom{Target: contract.Target{Labels: map[string]string{contract.LabelChangeGitops: "1", contract.LabelRepoCommit: "0123456789ab"}}}
}

// The cold start applies only when the gate's "too few samples" is the last word and the fix reverts the
// platform-found commit of the symptom's own workload, on the first try; everything else stays report-only.
func TestApplyColdStart(t *testing.T) {
	c := &Config{Gate: GateConfig{ColdStart: true}}
	acc := &gate.Accuracy{Ledger: emptyLedger{}}
	for _, tc := range []struct {
		name    string
		verdict gate.Verdict
		modify  func(*contract.Diagnosis, *contract.Symptom)
		extra   string
		want    bool
	}{
		{"few + platform commit revert", gate.VerdictFew, nil, "", true},
		{"low accuracy", gate.VerdictLow, nil, "", false},
		{"downgraded", gate.VerdictDowngraded, nil, "", false},
		{"report-only after the gate for another reason", gate.VerdictFew, nil, "the allow-list does not allow it", false},
		{"another op", gate.VerdictFew, func(d *contract.Diagnosis, _ *contract.Symptom) { d.Fix.Op = "resync" }, "", false},
		{"needs a human", gate.VerdictFew, func(d *contract.Diagnosis, _ *contract.Symptom) { d.Fix.NeedsHuman = []string{"x"} }, "", false},
		{"upstream commit", gate.VerdictFew, func(d *contract.Diagnosis, _ *contract.Symptom) {
			d.Fix.Fields = map[string]any{"kind": "Deployment", "name": "postgres"}
		}, "", false},
		{"no repository fact", gate.VerdictFew, func(_ *contract.Diagnosis, s *contract.Symptom) { s.Target.Labels[contract.LabelChangeGitops] = "0" }, "", false},
		{"no commit", gate.VerdictFew, func(_ *contract.Diagnosis, s *contract.Symptom) { s.Target.Labels[contract.LabelRepoCommit] = "none" }, "", false},
		{"facts on the alert, not the target", gate.VerdictFew, func(_ *contract.Diagnosis, s *contract.Symptom) {
			s.Labels, s.Target.Labels = s.Target.Labels, nil
		}, "", false},
		{"second try", gate.VerdictFew, func(_ *contract.Diagnosis, s *contract.Symptom) {
			s.Annotations = map[string]string{AnnotationPreviousFixes: "p1"}
		}, "", false},
	} {
		d, s := revertDiag(), commitSymptom()
		if tc.modify != nil {
			tc.modify(&d, &s)
		}
		v := okVerdict(tc.verdict)
		g := c.coldStartGate(denyGate{}, v)
		got, err := c.gateTierDiagnoser(gatedDiagnoser{g: g, d: d, extra: tc.extra}).Diagnose(context.Background(), s)
		if err != nil {
			t.Fatal(err)
		}
		on := got.GateTier == contract.GateTierColdStart && !got.ReportOnly
		if on != tc.want {
			t.Errorf("%s: tier %q report-only %v reason %q, want cold start %v", tc.name, got.GateTier, got.ReportOnly, got.Reason, tc.want)
		}
		if !on && got.GateTier != "" {
			t.Errorf("%s: tier %q without the cold start", tc.name, got.GateTier)
		}
		if on && (!strings.HasPrefix(got.Reason, "conclusion checked; ") || !strings.Contains(got.Reason, "样本不足")) {
			t.Errorf("%s: reason %q", tc.name, got.Reason)
		}
	}
	// keyed by the model the record is empty, but the category's record over all models is bad: no cold start
	byModel := func(_ context.Context, _ string, _ contract.Layer, _, model string) (gate.Verdict, string, error) {
		if model == "" {
			return gate.VerdictLow, "", nil
		}
		return gate.VerdictFew, "", nil
	}
	got, _ := c.gateTierDiagnoser(gatedDiagnoser{g: c.coldStartGate(denyGate{}, byModel), d: revertDiag()}).Diagnose(context.Background(), commitSymptom())
	if got.GateTier != "" || !got.ReportOnly {
		t.Errorf("another model's low record: %+v", got)
	}
	// the real gate on an empty ledger says few
	if v, _, _ := acc.VerdictModel(context.Background(), "image_pull_failure", contract.L1Config, "ai", "m1"); v != gate.VerdictFew {
		t.Errorf("empty ledger: %s", v)
	}
}

// The lab bypass marks the diagnosis (and so its outcome: gate_bypassed).
func TestLabBypassMarksGateTier(t *testing.T) {
	c := &Config{Gate: GateConfig{LabBypass: true}}
	g := c.gate(denyGate{}, slog.New(slog.DiscardHandler))
	got, err := c.gateTierDiagnoser(gatedDiagnoser{g: g, d: revertDiag()}).Diagnose(context.Background(), commitSymptom())
	if err != nil || got.GateTier != contract.GateTierLabBypass || got.ReportOnly {
		t.Errorf("%+v %v", got, err)
	}
}

// labelLedger: the outcomes the gate ledger forwards; Outcomes answers from the ones it already holds.
type labelLedger struct{ outs []contract.Outcome }

func (l *labelLedger) RecordOutcome(_ context.Context, o contract.Outcome, _ *contract.Case) (port.PR, error) {
	l.outs = append([]contract.Outcome{o}, l.outs...)
	return port.PR{}, nil
}
func (l *labelLedger) Outcomes(_ context.Context, cat, _ string, _ int) ([]contract.Outcome, error) {
	var out []contract.Outcome
	for _, o := range l.outs {
		if cat == "" || o.Category == cat {
			out = append(out, o)
		}
	}
	return out, nil
}

// Outcomes carry the data class and the bypass mark; a cold-start outcome is labeled from the human's action, every
// fifth merge label left for the human (audit); a rejection without "wrong diagnosis / wrong fix" is no sample.
func TestGateLedgerLabels(t *testing.T) {
	ctx := context.Background()
	st := newStore()
	inner := &labelLedger{}
	c := &Config{DataClass: "synthetic", Gate: GateConfig{ColdStart: true}}
	l := c.gateLedger(inner, st)
	at := time.Now().UTC()
	put := func(id, tier string) {
		d := revertDiag()
		d.GateTier = tier
		if err := st.PutIncident(ctx, port.Incident{ID: id, Diagnosis: &d}); err != nil {
			t.Fatal(err)
		}
	}
	rec := func(o contract.Outcome) contract.Outcome {
		o.Category = "image_pull_failure"
		if _, err := l.RecordOutcome(ctx, o, nil); err != nil {
			t.Fatal(err)
		}
		return inner.outs[0]
	}
	put("plain", "")
	if o := rec(contract.Outcome{Incident: "plain", State: contract.OutcomeReportOnly}); o.DataClass != "synthetic" || o.GateBypassed || o.Human != "" {
		t.Errorf("plain: %+v", o)
	}
	put("bypassed", contract.GateTierLabBypass)
	if o := rec(contract.Outcome{Incident: "bypassed", State: contract.OutcomeResolved}); !o.GateBypassed {
		t.Errorf("bypassed: %+v", o)
	}
	put("rej-wrong", contract.GateTierColdStart)
	if o := rec(contract.Outcome{Incident: "rej-wrong", PR: "1", State: contract.OutcomeRejected, Note: "关闭: 修法错, 这个提交不是病根"}); o.Human != "incorrect" || o.LabelSource != contract.LabelReject {
		t.Errorf("rejected as wrong: %+v", o)
	}
	put("rej-none", contract.GateTierColdStart)
	if o := rec(contract.Outcome{Incident: "rej-none", PR: "1", State: contract.OutcomeRejected, Note: "PR closed"}); o.Human != "" || o.LabelSource != "" {
		t.Errorf("rejected without a reason: %+v", o)
	}
	var sources []string
	for i := 1; i <= 6; i++ {
		id := "m" + string(rune('0'+i))
		put(id, contract.GateTierColdStart)
		o := rec(contract.Outcome{Incident: id, PR: "1", MergedAt: &at, State: contract.OutcomeResolved, Verified: []string{contract.VerifiedCause}})
		sources = append(sources, o.LabelSource+":"+o.Human)
		if o.MergeVerdict != "correct" {
			t.Errorf("%s: merge verdict %q", id, o.MergeVerdict)
		}
	}
	want := "merge:correct merge:correct merge:correct merge:correct audit: merge:correct"
	if got := strings.Join(sources, " "); got != want {
		t.Errorf("merge labels %q, want %q", got, want)
	}
	if !RejectedAsWrong("closing: Wrong diagnosis") || !RejectedAsWrong("診断誤り") || RejectedAsWrong("not now") {
		t.Error("RejectedAsWrong")
	}
	// cold start off (lab bypass only): no labels, but the class and the mark
	c2 := &Config{DataClass: "synthetic", Gate: GateConfig{LabBypass: true}}
	inner2 := &labelLedger{}
	l2 := c2.gateLedger(inner2, st)
	if _, err := l2.RecordOutcome(ctx, contract.Outcome{Incident: "m1", PR: "1", MergedAt: &at, State: contract.OutcomeResolved, Verified: []string{contract.VerifiedCause}}, nil); err != nil {
		t.Fatal(err)
	}
	if o := inner2.outs[0]; o.Human != "" || o.DataClass != "synthetic" {
		t.Errorf("lab bypass only: %+v", o)
	}
}
