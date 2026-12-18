package propose

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/fixer/live"
	"github.com/MIERAI/remedy-platform/internal/forge/direct"
	"github.com/MIERAI/remedy-platform/internal/forge/localgit"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/store"
)

// liveFixer: records the live op it was asked to apply; answers ok (or refuses) and names a cause check.
type liveFixer struct {
	got    []contract.FixSpec
	refuse string
	check  *contract.VerifyCheck
}

func (f *liveFixer) Capabilities(context.Context, string) ([]string, error) { return live.Ops(), nil }
func (f *liveFixer) Apply(_ context.Context, plugin, workdir string, _ contract.Target, c contract.FixSpec) (contract.PluginResponse, error) {
	f.got = append(f.got, c)
	if f.refuse != "" {
		return contract.PluginResponse{Schema: contract.SchemaPlugin, Error: f.refuse}, nil
	}
	return contract.PluginResponse{Schema: contract.SchemaPlugin, OK: true, Summary: "kubectl exec ...: ALTER DATABASE"}, nil
}
func (f *liveFixer) Check(string) *contract.VerifyCheck { return f.check }

func liveCase() (contract.Symptom, contract.Diagnosis) {
	s := contract.Symptom{Schema: contract.SchemaSymptom, ID: "sym-db", Fingerprint: "fp-db", Kind: "availability-burn", Source: "prometheus-alerts",
		Target: contract.Target{Kind: "k8s-workload", Name: "web", Namespace: "shop"}, StartsAt: t0,
		Labels: map[string]string{"alertname": "ErrorBudgetBurn", "namespace": "shop"}}
	d := contract.Diagnosis{Schema: contract.SchemaDiagnosis, ID: "diag-db", Symptom: "sym-db", By: "ai",
		Conclusion: &contract.Conclusion{Cause: "the database was renamed", Category: "db_internal", Layer: contract.L0NoFix, Where: "db_internal"},
		Fix: &contract.FixSpec{Plugin: live.Plugin, Op: live.OpExec, Fields: map[string]any{"kind": "deploy", "name": "postgres", "namespace": "shop",
			"command": "psql -c 'ALTER DATABASE app_archive RENAME TO app'"}}, At: t0}
	return s, d
}

func liveProposer(t *testing.T, f port.Fixer) *Proposer {
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return &Proposer{Store: st, Forge: direct.Forge{Inner: localgit.New()}, Fixer: f, MaxPRsPerDay: 10, Now: func() time.Time { return t0 },
		LiveVerify: &contract.VerifySpec{Source: "prometheus", Within: "12m", Hold: "2m"}}
}

func TestLiveOpAppliedDirectly(t *testing.T) {
	s, d := liveCase()
	f := &liveFixer{}
	p := liveProposer(t, f)
	res, err := p.Handle(context.Background(), Input{Incident: "inc-db", Symptom: s, Diagnosis: d})
	if err != nil || res.Action != ActionOpen || res.PR == nil {
		t.Fatalf("%+v %v", res, err)
	}
	if res.PR.State != "merged" || res.PR.Repo != direct.Repo("shop") || res.PR.MergedAt == nil {
		t.Errorf("PR record %+v", res.PR)
	}
	if len(f.got) != 1 || f.got[0].Fields[ProposalField] != res.Proposal.ID {
		t.Errorf("applied %+v", f.got)
	}
	v := res.Proposal.Verify
	if v == nil || !strings.Contains(v.Query, `alertname="ErrorBudgetBurn"`) || v.Within != "12m" || v.Cause != nil {
		t.Errorf("verify %+v", v)
	}
	if res.Proposal.Why == "" {
		t.Errorf("no summary on the proposal")
	}
	// the change's own cause check, and a free session's
	d.Fix.Fields[live.FieldCheckSource], d.Fix.Fields[live.FieldCheckQuery], d.Fix.Fields[live.FieldCheckExpect] = "exec", "exec:deploy/postgres psql -tAc 'select 1'", "== 1"
	res, _ = liveProposer(t, &liveFixer{}).Handle(context.Background(), Input{Incident: "inc-db2", Symptom: s, Diagnosis: d})
	if c := res.Proposal.Verify.Cause; c == nil || c.Source != "exec" || c.Expect != "== 1" {
		t.Errorf("cause %+v", c)
	}
	_, d = liveCase()
	ff := &liveFixer{check: &contract.VerifyCheck{Source: "prometheus", Query: "up", Expect: "== 1"}}
	res, _ = liveProposer(t, ff).Handle(context.Background(), Input{Incident: "inc-db3", Symptom: s, Diagnosis: d})
	if c := res.Proposal.Verify.Cause; c == nil || c.Query != "up" {
		t.Errorf("free check %+v", c)
	}
}

func TestLiveOpRefusedAndUnverifiable(t *testing.T) {
	s, d := liveCase()
	_, err := liveProposer(t, &liveFixer{refuse: "exit 1: no such database"}).Handle(context.Background(), Input{Incident: "inc", Symptom: s, Diagnosis: d})
	var r *Refusal
	if !errors.As(err, &r) || !strings.Contains(r.Reason, "no such database") {
		t.Errorf("err %v", err)
	}
	// no check at all: not applied
	p := liveProposer(t, &liveFixer{})
	p.LiveVerify = nil
	res, err := p.Handle(context.Background(), Input{Incident: "inc", Symptom: s, Diagnosis: d})
	if err != nil || res.Action != ActionNone {
		t.Errorf("%+v %v", res, err)
	}
	// a gitops fix of an L0 conclusion stays ineligible (only live ops act whatever the layer)
	d.Fix = &contract.FixSpec{Plugin: "gitops", Op: "resync"}
	if ok, _ := Eligible(d); ok {
		t.Errorf("L0 gitops fix eligible")
	}
}
