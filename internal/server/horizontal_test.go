package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/regress"
	"github.com/MIERAI/remedy-platform/internal/scan"
	"github.com/MIERAI/remedy-platform/internal/verify"
)

type fakeScanner struct {
	rep  scan.Report
	got  []scan.Trigger
	busy map[string]string
}

func (f *fakeScanner) Scan(_ context.Context, t scan.Trigger, busy map[string]string) (scan.Report, error) {
	f.got, f.busy = append(f.got, t), busy
	r := f.rep
	r.Trigger = t
	return r, nil
}

func resolvedFix(id string) port.Incident {
	at := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	return port.Incident{ID: id, State: StateResolved,
		Symptom:   contract.Symptom{Source: "prometheus-alerts", Target: contract.Target{Kind: "k8s-workload", Namespace: "storefront-zoo", Name: "worker", Repo: "/g"}},
		Diagnosis: &contract.Diagnosis{By: "ai", Conclusion: &contract.Conclusion{Category: "resource_limit_misconfiguration", Layer: contract.L1Config}},
		Proposal: &contract.Proposal{ID: "p1", Category: "resource_limit_misconfiguration", Layer: contract.L1Config,
			Target: contract.Target{Kind: "k8s-workload", Namespace: "storefront-zoo", Name: "worker", Repo: "/g"},
			Change: contract.FixSpec{Plugin: "gitops", Op: "set-resources", Fields: map[string]any{"limits.memory": "64Mi"}}},
		PR:      &port.PR{ID: "b", Branch: "b", MergedAt: &at},
		Outcome: &contract.Outcome{Incident: id, State: contract.OutcomeResolved, Category: "resource_limit_misconfiguration", Op: "gitops/set-resources", PR: "b"}}
}

func findings() []scan.Finding {
	fix := &contract.FixSpec{Plugin: "gitops", Op: "set-resources", Fields: map[string]any{"container": "api", "limits.memory": "64Mi"}}
	v := 0.9
	return []scan.Finding{
		{Class: scan.ClassMemory, Checks: []string{"memory-near-limit"}, Namespace: "storefront-zoo", Workload: "api", Container: "api", Severity: scan.Active,
			Summary: "峰值 = 上限的 90%", Category: "resource_limit_misconfiguration", Fix: fix,
			Evidence: []contract.Evidence{{Name: "peak", Source: "prometheus", Query: "q", Value: &v}}},
		{Class: scan.ClassMemory, Checks: []string{"memory-limit-below-floor"}, Namespace: "storefront-zoo", Workload: "web", Container: "web", Severity: scan.Latent,
			Category: "resource_limit_misconfiguration", Fix: fix, Handled: "inc-web"},
		{Class: scan.ClassMemory, Checks: []string{"memory-limit-missing"}, Namespace: "storefront-zoo", Workload: "x", Container: "x", Severity: scan.Latent,
			Category: "resource_limit_misconfiguration"},
	}
}

func scanServer(t *testing.T, openPRs bool) (*Server, *memStore, *fakeScanner, string) {
	st := newStore()
	fs := &fakeScanner{rep: scan.Report{Classes: []string{"memory"}, Scope: "namespace", Findings: findings(), Clean: []string{"storefront-zoo/postgres"}}}
	dir := t.TempDir()
	_, err := New(Deps{Store: st, Diagnoser: nopDiag{}, Proposer: &fakeProposer{}, Forge: &fakeForge{prs: map[string]port.PR{}}, Verifier: nil,
		Horizontal: &Horizontal{Scanner: fs, Reports: dir, OpenPRs: openPRs}}, Options{ReportOnly: false})
	if err == nil {
		t.Fatal("verifier is required")
	}
	s, err := New(Deps{Store: st, Diagnoser: nopDiag{}, Proposer: &fakeProposer{}, Forge: &fakeForge{prs: map[string]port.PR{}}, Verifier: newVerifier(),
		Horizontal: &Horizontal{Scanner: fs, Reports: dir, OpenPRs: openPRs}}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	return s, st, fs, dir
}

func TestHorizontalReportOnlyByDefault(t *testing.T) {
	s, st, fs, dir := scanServer(t, false)
	inc := resolvedFix("inc-w")
	_ = st.PutIncident(context.Background(), inc)
	_ = st.PutIncident(context.Background(), port.Incident{ID: "inc-web", State: StatePROpen, Symptom: contract.Symptom{Target: contract.Target{Namespace: "storefront-zoo", Name: "web"}}})
	var r Report
	s.horizontal(context.Background(), &r, inc, time.Now())
	if len(fs.got) != 1 || fs.got[0].Change.Op != "set-resources" || fs.got[0].Target.Name != "worker" || fs.busy["storefront-zoo/web"] != "inc-web" {
		t.Fatalf("trigger %+v busy %v", fs.got, fs.busy)
	}
	if len(r.Scans) != 1 || len(st.inc) != 2 || len(r.Errors) != 0 {
		t.Fatalf("report-only scan opened incidents: %+v (%d incidents)", r, len(st.inc))
	}
	b, _ := os.ReadFile(filepath.Join(dir, "scan-inc-w.md"))
	if !strings.Contains(string(b), "横向扫描") || !strings.Contains(string(b), "只出报告") || !strings.Contains(string(b), "storefront-zoo/api") {
		t.Fatalf("report:\n%s", b)
	}
	if _, err := os.Stat(filepath.Join(dir, "scan-inc-w.json")); err != nil {
		t.Fatal(err)
	}
}

func TestHorizontalLabOpensDiagnosedIncidents(t *testing.T) {
	s, st, _, _ := scanServer(t, true)
	inc := resolvedFix("inc-w")
	_ = st.PutIncident(context.Background(), inc)
	var r Report
	s.horizontal(context.Background(), &r, inc, time.Now())
	if len(r.Opened) != 1 {
		t.Fatalf("opened %v errors %v", r.Opened, r.Errors)
	}
	got, _ := st.GetIncident(context.Background(), r.Opened[0])
	d := got.Diagnosis
	if got.State != StateDiagnosed || got.Symptom.Source != SourceHorizontalScan || got.Symptom.Target.Name != "api" || got.Symptom.Target.Repo != "/g" ||
		d == nil || d.By != "rule" || d.Conclusion.Layer != contract.L1Config || d.Fix == nil || len(d.Hypotheses[0].Claims) != 1 {
		t.Fatalf("incident %+v diagnosis %+v", got, d)
	}
	// again (another verified fix): the open one is not duplicated
	var r2 Report
	s.horizontal(context.Background(), &r2, inc, time.Now())
	if len(r2.Opened) != 0 {
		t.Fatalf("duplicate %v", r2.Opened)
	}
	// a fix of a scan incident does not scan again
	var r3 Report
	sc := *got
	sc.State, sc.Proposal = StateResolved, inc.Proposal
	s.horizontal(context.Background(), &r3, sc, time.Now())
	if len(r3.Scans) != 0 {
		t.Fatal("scan from a scan incident")
	}
	// mitigation fixes do not scan
	mit := resolvedFix("inc-m")
	mit.Proposal.Track = contract.TrackMitigation
	var r4 Report
	s.horizontal(context.Background(), &r4, mit, time.Now())
	if len(r4.Scans) != 0 {
		t.Fatal("scan after a mitigation")
	}
}

type recRegress struct {
	begun    []string
	finished []port.Incident
}

func (r *recRegress) Begin(_ context.Context, id string, _ contract.Symptom, _ time.Time) error {
	r.begun = append(r.begun, id)
	return nil
}
func (r *recRegress) Finish(_ context.Context, inc port.Incident) (string, error) {
	r.finished = append(r.finished, inc)
	return "/x/" + inc.ID + ".json", nil
}

func TestCaptureOnClose(t *testing.T) {
	st := newStore()
	rr := &recRegress{}
	s := &Server{d: Deps{Store: st, Regress: rr}}
	inc := resolvedFix("inc-w")
	_ = st.PutIncident(context.Background(), inc)
	var r Report
	s.capture(context.Background(), &r, *inc.Outcome)
	if len(rr.finished) != 1 || len(r.Fixtures) != 1 {
		t.Fatalf("%+v", r)
	}
	for _, o := range []contract.Outcome{
		{Incident: "inc-w", State: contract.OutcomeNotEffective},
		{Incident: "inc-w", State: contract.OutcomeMitigated, Track: contract.TrackMitigation},
		{Incident: "inc-w", State: contract.OutcomeRejected, Track: contract.TrackMitigation},
	} {
		s.capture(context.Background(), &r, o)
	}
	if len(rr.finished) != 1 {
		t.Fatalf("captured a non-final outcome: %d", len(rr.finished))
	}
}

func TestRegressionAndScanConfigChecks(t *testing.T) {
	dir := t.TempDir()
	write := func(body string) error {
		p := filepath.Join(dir, "remedy.yaml")
		if err := os.WriteFile(p, []byte(withMode("sources: {prometheus: {type: prometheus, url: http://x}}\nrules: [../../rules]\nstate: s\n"+body)), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := LoadConfig(p)
		return err
	}
	if err := write("regression: {dir: f, data_class: company}\n"); err == nil {
		t.Error("company data class accepted")
	}
	if err := write("regression: {dir: f, data_class: personal}\n"); err != nil {
		t.Error(err)
	}
	if err := write("horizontal_scan: {open_prs: true}\n"); err == nil {
		t.Error("open_prs without lab")
	}
	if err := write("lab: true\nmode: report-only\nreports: r\nhorizontal_scan: {open_prs: true}\n"); err == nil {
		t.Error("open_prs in report-only")
	}
	if err := write("lab: true\nhorizontal_scan: {open_prs: true, source: prometheus, scope: namespace, memory_floor: 32Mi}\n"); err != nil {
		t.Error(err)
	}
	if err := write("horizontal_scan: {scope: cluster}\n"); err == nil {
		t.Error("bad scope")
	}
	_ = regress.Schema
}

type nopDiag struct{}

func (nopDiag) Diagnose(context.Context, contract.Symptom) (contract.Diagnosis, error) {
	return contract.Diagnosis{}, nil
}

func newVerifier() *verify.Verifier { return &verify.Verifier{Hold: verify.NewMemHold()} }
