package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
	"github.com/MIERAI/remedy-platform/internal/fixer/live"
	"github.com/MIERAI/remedy-platform/internal/forge/direct"
	"github.com/MIERAI/remedy-platform/internal/intake"
	"github.com/MIERAI/remedy-platform/internal/policy"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/propose"
)

const liveAI = "ai: {model: m, command: [cat], sources: [prometheus]}\n"
const liveBlock = "live_actions: {kubeconfig: /k, namespace: shop, exec_evidence: true, verify: {source: prometheus, within: 12m, hold: 2m}}\n"
const freeBlock = "free_repair: {kubeconfig: /k, namespace: shop, foreign_namespaces: '^shop-.+$', repo: /g, verify: {source: prometheus, within: 12m}}\n"

// Full power is for synthetic data only, whichever part asks for it.
func TestLiveNeedsSyntheticData(t *testing.T) {
	for _, tc := range []struct{ body, err string }{
		{liveAI + liveBlock, "need data_class: synthetic"},
		{"data_class: personal\n" + liveAI + freeBlock, "need data_class: synthetic"},
		{"data_class: production\naction_policy: {allow: {default: ['*']}}\n", `"*" (every action) needs data_class: synthetic`},
		{"action_policy: {allow: {rules: [{where: db_internal, actions: ['*']}]}}\n", "needs data_class: synthetic"},
		{"data_class: synthetic\naction_policy: {allow: {default: ['*'], mitigations: ['*']}}\n", ""},
		{"data_class: synthetic\n" + liveAI + liveBlock, ""},
		{"data_class: synthetic\n" + liveAI + freeBlock, ""},
		{"data_class: synthetic\n" + liveAI + liveBlock + freeBlock, "turn on one of them"},
		{"data_class: synthetic\n" + liveBlock, "need an ai section"},
		{"data_class: synthetic\n" + liveAI + "live_actions: {kubeconfig: /k}\n", "verify {source, within} is required"},
		{"data_class: synthetic\n" + liveAI + "live_actions: {verify: {source: prometheus, within: 1m}}\n", "kubeconfig is required"},
		{"data_class: synthetic\n" + liveAI + "free_repair: {kubeconfig: /k, verify: {source: prometheus, within: 1m}}\n", "namespace is required"},
		{"data_class: synthetic\naction_policy: {allow: {default: ['live/exec', 'live/k8s-delete']}}\n", ""},
	} {
		_, err := loadYAML(t, labBase+tc.body)
		switch {
		case tc.err == "" && err != nil:
			t.Errorf("%q: unexpected error %v", tc.body, err)
		case tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)):
			t.Errorf("%q: want error %q, got %v", tc.body, tc.err, err)
		}
	}
}

func liveDiag() contract.Diagnosis {
	return contract.Diagnosis{Schema: contract.SchemaDiagnosis, ID: "d", By: "ai", ReportOnly: true, Reason: "a human changes the database",
		Conclusion: &contract.Conclusion{Category: "db_internal", Where: "db_internal", Layer: contract.L0NoFix, Cause: "renamed", Confidence: 0.9}}
}

// The safety gate decides on a live op like on any fix: the default allow-list's database row stops it, "*" lets it through.
func TestLiveOpThroughTheGate(t *testing.T) {
	op := &contract.FixSpec{Plugin: live.Plugin, Op: live.OpExec, Fields: map[string]any{"kind": "deploy", "name": "postgres", "command": "true"}}
	v1 := &decide.AllowPolicy{NeedsHuman: true, Rules: []decide.AllowRule{{Where: "db_internal", Actions: []string{}}}, Default: []string{"revert", "gitops/resync"}, Mitigations: []string{}}
	v3 := &decide.AllowPolicy{Default: []string{decide.ActionAll}, Mitigations: []string{decide.ActionAll}}
	for name, tc := range map[string]struct {
		allow *decide.AllowPolicy
		kept  bool
	}{"v1": {v1, false}, "v3": {v3, true}, "off": {nil, true}} {
		d := liveDiag()
		d.Fix, d.ReportOnly = op, false
		(&policy.Gate{Allow: tc.allow}).Check(&d, nil, nil)
		if (d.Fix != nil && !d.ReportOnly) != tc.kept {
			t.Errorf("%s: fix %v report-only %v reason %q", name, d.Fix, d.ReportOnly, d.Reason)
		}
	}
	// "*" in mitigations allows any mitigation op
	d := liveDiag()
	d.Mitigation = &contract.Mitigation{Fix: contract.FixSpec{Plugin: "gitops", Op: "rollback"}}
	if _, why := v3.Final(&d); why != "" || d.Mitigation.ReportOnly {
		t.Errorf("mitigation: %q", why)
	}
}

type fixedDiagnoser struct{ d contract.Diagnosis }

func (f fixedDiagnoser) Diagnose(context.Context, contract.Symptom) (contract.Diagnosis, error) {
	return f.d, nil
}

type replyModel struct{ r string }

func (m replyModel) ID() string                                       { return "m" }
func (m replyModel) Complete(context.Context, string) (string, error) { return m.r, nil }

func TestLiveDiagnoser(t *testing.T) {
	s := contract.Symptom{ID: "s", Target: contract.Target{Kind: "k8s-workload", Namespace: "shop", Name: "web"}}
	l := &liveDiagnoser{inner: fixedDiagnoser{liveDiag()}, model: replyModel{`{"op":"exec","kind":"Deployment","name":"postgres","command":"psql -c 'ALTER DATABASE a RENAME TO app'","why":"rename back"}`}}
	d, err := l.Diagnose(context.Background(), s)
	if err != nil || d.Fix == nil || d.Fix.Op != live.OpExec || d.ReportOnly || !strings.Contains(d.Reason, "rename back") {
		t.Fatalf("%+v %v", d, err)
	}
	l.model = replyModel{`{"op":null,"why":"nothing"}`}
	if d, _ = l.Diagnose(context.Background(), s); d.Fix != nil || !d.ReportOnly {
		t.Errorf("none: %+v", d)
	}
	l.free = true
	if d, _ = l.Diagnose(context.Background(), s); d.Fix == nil || d.Fix.Op != live.OpFree || d.Fix.Fields["cause"] != "renamed" || d.ReportOnly {
		t.Errorf("free: %+v", d)
	}
	// a diagnosis with a fix the platform makes, or one that names no fault, is left alone
	for _, mut := range []func(*contract.Diagnosis){
		func(d *contract.Diagnosis) {
			d.ReportOnly, d.Fix = false, &contract.FixSpec{Plugin: "gitops", Op: "revert-change"}
		},
		func(d *contract.Diagnosis) { d.Conclusion.Where = string(decide.NotAFault) },
		func(d *contract.Diagnosis) { d.Conclusion = nil },
	} {
		in := liveDiag()
		mut(&in)
		l.inner = fixedDiagnoser{in}
		if d, _ = l.Diagnose(context.Background(), s); d.Fix != nil && d.Fix.Plugin == live.Plugin {
			t.Errorf("acted on %+v", in)
		}
	}
}

func TestWireLive(t *testing.T) {
	c, err := loadYAML(t, labBase+"data_class: synthetic\nstate: /s\n"+liveAI+liveBlock)
	if err != nil {
		t.Fatal(err)
	}
	pa := &ProposeAdapter{P: &propose.Proposer{}}
	p, f, err := c.wireLive(pa, nil, nil, Sources{})
	if err != nil {
		t.Fatal(err)
	}
	lf, ok := p.(*ProposeAdapter).P.Fixer.(*live.Fixer)
	if !ok || lf.Exec == nil || lf.Free != nil || lf.Exec.Audit == nil || !strings.HasSuffix(lf.Exec.Audit.Path, "live-audit.jsonl") {
		t.Fatalf("fixer %+v", p.(*ProposeAdapter).P.Fixer)
	}
	if _, ok := f.(direct.Forge); !ok {
		t.Errorf("forge %T", f)
	}
	if v := p.(*ProposeAdapter).P.LiveVerify; v == nil || v.Within != "12m" {
		t.Errorf("verify %+v", v)
	}
	// off: unchanged
	off, _ := loadYAML(t, labBase)
	if p2, _, _ := off.wireLive(pa, nil, nil, nil); p2 != pa {
		t.Errorf("off changed the proposer")
	}
}

// A live op leaves the same record a PR does (the incident's proposal and its PR record, here the fake proposer's;
// propose.Opener.Direct gives a direct.Applied one): the repeat-fix limit counts it. 2 within 30m, then a human.
func TestLiveOpCountedByRepeatLimit(t *testing.T) {
	g := newCascadeRig(t, Options{Repeat: &decide.RepeatLimit{Limit: 2, Window: 30 * time.Minute}})
	g.s.d.Diagnoser = &liveDiagnoser{inner: fixedDiagnoser{liveDiag()},
		model: replyModel{`{"op":"restart","kind":"Deployment","name":"postgres","why":"recreate"}`}}
	prop := stampedProposer{g.prop, g.clock.now}
	g.s.d.Proposer = prop
	var last port.Incident
	for i := range 5 {
		id := "db-" + string(rune('a'+i))
		sy := sym(id, intake.KindRolloutStuck, "shop", "api", time.Duration(i)*time.Minute)
		sy.StartsAt = g.clock.now().Add(-time.Minute)
		g.alert.set(sy)
		g.once(t)
		inc := g.state(id)
		if inc.State == StatePROpen {
			inc.State = StateResolved
			g.put(t, inc)
		}
		last = inc
		g.alert.set()
		g.once(t)
		g.clock.add(time.Minute)
	}
	if prop.n != 2 || last.State != StateReportOnly || last.Outcome == nil || !strings.Contains(last.Outcome.Note, "live/restart") {
		t.Fatalf("%d live ops, last %s %+v", prop.n, last.State, last.Outcome)
	}
}
