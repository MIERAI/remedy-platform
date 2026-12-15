package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/context/factorymanifest"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/intake"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
	"github.com/MIERAI/remedy-platform/internal/verify"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time      { return c.t }
func (c *clock) add(d time.Duration) { c.t = c.t.Add(d) }

type harness struct {
	s      *Server
	store  *memStore
	forge  *fakeForge
	prop   *fakeProposer
	ledger *fakeLedger
	prom   *promFake
	clock  *clock
}

const api = "inventory.adjust-stock"

func newHarness(t *testing.T, opts Options) *harness {
	t.Helper()
	h := &harness{store: newStore(), forge: &fakeForge{prs: map[string]port.PR{}}, ledger: &fakeLedger{},
		clock: &clock{t: time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)}}
	h.prop = &fakeProposer{forge: h.forge}
	h.prom = &promFake{values: map[string]*float64{
		`top="3"`:                      fp(0.93),
		`top="1"`:                      fp(0.6),
		`factory_hotkey_window_writes`: fp(1000),
		`factory_hotkey_write_seconds`: fp(1.4),
		`container_cpu_usage_seconds`:  fp(0.3),
		`rpc_request_duration_seconds`: fp(1.9),
		`rpc_requests_total`:           fp(30),
	}}
	srcs := Sources{"prometheus": h.prom}
	mapper, err := intake.NewMapper(intake.MappingConfig{Dedupe: intake.DedupeKind, Rules: []intake.AlertRule{
		{Alert: "FactoryHotKeySkew", Kind: "hotkey-skew"}, {Alert: "FactoryHotKeyLockWait", Kind: "hotkey-skew"}}})
	if err != nil {
		t.Fatal(err)
	}
	cfg := &Config{Rules: []string{"../../rules"}}
	diag, err := RuleEngine(cfg, srcs)
	if err != nil {
		t.Fatal(err)
	}
	fm := factorymanifest.New(factorymanifest.Config{File: "../context/factorymanifest/testdata/manifest.json", Repo: "inventory",
		Root: "../context/factorymanifest/testdata/project", ProjectDir: "inventory", Namespace: "remedy-lab", Name: "inventory"})
	h.s, err = New(Deps{
		Scanners:  []intake.Scanner{&intake.Alerts{Q: h.prom, Mapper: mapper}},
		Context:   []port.ContextProvider{fm},
		Diagnoser: diag, Proposer: h.prop, Forge: h.forge, Store: h.store, Ledger: h.ledger,
		Verifier: &verify.Verifier{Sources: srcs, Hold: verify.NewMemHold(), Now: h.clock.now},
		Reporter: &MarkdownReporter{Dir: t.TempDir()}, // used in report-only mode only
		Now:      h.clock.now,
	}, opts)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *harness) fire(names ...string) {
	h.prom.mu.Lock()
	defer h.prom.mu.Unlock()
	h.prom.alerts = nil
	for _, n := range names {
		h.prom.alerts = append(h.prom.alerts, prometheus.Sample{Labels: map[string]string{
			"__name__": "ALERTS", "alertname": n, "alertstate": "firing", "api": api, "severity": "ticket"}, Value: 1})
	}
}

func (h *harness) once(t *testing.T) Report {
	t.Helper()
	r, err := h.s.Once(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (h *harness) only(t *testing.T) port.Incident {
	t.Helper()
	if len(h.store.inc) != 1 {
		t.Fatalf("want 1 incident, have %d", len(h.store.inc))
	}
	for _, i := range h.store.inc {
		return i
	}
	panic("unreachable")
}

// Scenario A (design §2) end to end with the real rule engine: alert → hotspot-row-lock → PR → merged →
// live → verify holds for 1h → resolved.
func TestScenarioAResolved(t *testing.T) {
	h := newHarness(t, Options{LiveAfter: 10 * time.Minute})
	h.fire("FactoryHotKeySkew", "FactoryHotKeyLockWait")
	r := h.once(t)
	if len(r.Opened) != 1 || len(r.PRs) != 1 || len(r.Errors) != 0 {
		t.Fatalf("pass 1: %+v", r)
	}
	inc := h.only(t)
	if inc.State != StatePROpen || inc.Diagnosis == nil || inc.Diagnosis.Rule != "hotspot-row-lock" {
		t.Fatalf("incident %+v / diagnosis %+v", inc.State, inc.Diagnosis)
	}
	tg := inc.Symptom.Target
	if tg.Namespace != "remedy-lab" || tg.Labels["procedure"] != "/inventory.inventory.v1.InventoryService/AdjustStock" || tg.Repo != "inventory" {
		t.Fatalf("enriched target %+v", tg)
	}
	if f := inc.Proposal.Change; f.Path != "同时抢" || f.Value != "是" || f.File != "inventory/design/inventory/AdjustStock.yaml" {
		t.Fatalf("fix %+v", f)
	}
	if v := inc.Proposal.Verify; v == nil || !strings.Contains(v.Query, `procedure="/inventory.inventory.v1.InventoryService/AdjustStock"`) {
		t.Fatalf("verify %+v", v)
	}

	// the same alerts again: no new incident, no second PR
	h.clock.add(time.Minute)
	if r = h.once(t); len(r.Opened) != 0 || len(r.PRs) != 0 {
		t.Fatalf("dedupe: %+v", r)
	}

	// a human merges; the fix is live 10 minutes later
	merged := h.clock.t.Add(5 * time.Minute)
	pr := *inc.PR
	pr.State, pr.MergedAt = "merged", &merged
	h.forge.set(pr)
	h.clock.add(6 * time.Minute)
	h.fire() // the hot-key alerts are gone (bucketed: no more hot-key metrics)
	h.once(t)
	inc = h.only(t)
	if inc.State != StateMerged || inc.LiveAt == nil || !inc.LiveAt.Equal(merged.Add(10*time.Minute)) {
		t.Fatalf("merged: %s %v", inc.State, inc.LiveAt)
	}

	// live: p99 is low now
	h.prom.set("rpc_request_duration_seconds", fp(0.04))
	h.clock.t = inc.LiveAt.Add(time.Minute)
	h.once(t)
	if inc = h.only(t); inc.State != StateVerifying {
		t.Fatal(inc.State)
	}
	h.clock.add(time.Hour)
	r = h.once(t)
	inc = h.only(t)
	if inc.State != StateResolved || len(h.ledger.got) != 1 || h.ledger.got[0].State != contract.OutcomeResolved {
		t.Fatalf("want resolved: %s %+v", inc.State, h.ledger.got)
	}
	o := h.ledger.got[0]
	if o.By != "rule" || o.Category != "hotspot" || o.Layer != contract.L2Spec || o.MergedAt == nil || o.VerifiedAt == nil {
		t.Fatalf("outcome %+v", o)
	}
}

func TestNotEffectiveRediagnosesWithPreviousFix(t *testing.T) {
	h := newHarness(t, Options{})
	h.fire("FactoryHotKeySkew")
	h.once(t)
	inc := h.only(t)
	merged := h.clock.t
	pr := *inc.PR
	pr.State, pr.MergedAt = "merged", &merged
	h.forge.set(pr)
	h.once(t) // merged, live at merge (LiveAfter 0)
	h.once(t) // verifying
	h.clock.add(7*24*time.Hour + time.Minute)
	h.once(t) // deadline → not-effective → diagnosing
	inc = h.only(t)
	if len(h.ledger.got) != 1 || h.ledger.got[0].State != contract.OutcomeNotEffective {
		t.Fatalf("ledger %+v", h.ledger.got)
	}
	if inc.State != StateDiagnosing || len(inc.PreviousFixes) != 1 {
		t.Fatalf("%s %v", inc.State, inc.PreviousFixes)
	}
	h.once(t) // re-diagnosed with the previous fix, proposed again
	last := h.prop.calls[len(h.prop.calls)-1]
	if last.Symptom.Annotations[AnnotationPreviousFixes] != inc.PreviousFixes[0] || len(last.PreviousFixes) != 1 {
		t.Fatalf("previous fixes not passed: %+v", last.Symptom.Annotations)
	}
	var tried []contract.PreviousFix
	if err := json.Unmarshal([]byte(last.Symptom.Annotations[AnnotationTried]), &tried); err != nil || len(tried) != 1 ||
		tried[0].Outcome != contract.OutcomeNotEffective || tried[0].Change == "" || tried[0].Note == "" {
		t.Fatalf("tried not passed: %v %+v", err, last.Symptom.Annotations[AnnotationTried])
	}
}

func TestAttemptCapHandsToHuman(t *testing.T) {
	h := newHarness(t, Options{})
	h.s.d.MaxAttempts = 1
	h.fire("FactoryHotKeySkew")
	h.once(t)
	inc := h.only(t)
	merged := h.clock.t
	pr := *inc.PR
	pr.State, pr.MergedAt = "merged", &merged
	h.forge.set(pr)
	h.once(t)
	h.once(t)
	h.clock.add(7*24*time.Hour + time.Minute)
	h.once(t) // not-effective → diagnosing
	calls := len(h.prop.calls)
	h.once(t) // one attempt used up: no new diagnosis / proposal
	inc = h.only(t)
	if inc.State != StateReportOnly || len(h.prop.calls) != calls || !strings.Contains(inc.Outcome.Note, "交给人") {
		t.Fatalf("state %s calls %d→%d outcome %+v", inc.State, calls, len(h.prop.calls), inc.Outcome)
	}
}

func TestRejectedAndManualLive(t *testing.T) {
	h := newHarness(t, Options{})
	h.fire("FactoryHotKeySkew")
	h.once(t)
	inc := h.only(t)
	closed := h.clock.t
	pr := *inc.PR
	pr.State, pr.ClosedAt, pr.Reason = "closed", &closed, "这个 SKU 本来就是热门, 已经限流"
	h.forge.set(pr)
	h.once(t)
	inc = h.only(t)
	if inc.State != StateRejected || h.store.rej[inc.Proposal.ID] != pr.Reason || h.ledger.got[0].State != contract.OutcomeRejected {
		t.Fatalf("%s %v %+v", inc.State, h.store.rej, h.ledger.got)
	}

	h = newHarness(t, Options{LiveManual: true})
	h.fire("FactoryHotKeySkew")
	h.once(t)
	inc = h.only(t)
	pr = *inc.PR
	pr.State, pr.MergedAt = "merged", &closed
	h.forge.set(pr)
	h.once(t)
	if inc = h.only(t); inc.State != StateMerged || inc.LiveAt != nil {
		t.Fatalf("manual live: %s %v", inc.State, inc.LiveAt)
	}
	if _, err := SetLive(context.Background(), h.store, "nope", h.clock.t); err == nil {
		t.Fatal("unknown incident accepted")
	}
	if inc, err := SetLive(context.Background(), h.store, inc.ID, h.clock.t); err != nil || inc.LiveAt == nil {
		t.Fatal(err)
	}
}

func TestReportOnlyNoFixAndHeld(t *testing.T) {
	// no rule matches (CPU busy) → report-only
	h := newHarness(t, Options{})
	h.prom.set("container_cpu_usage_seconds", fp(0.95))
	h.fire("FactoryHotKeySkew")
	h.once(t)
	if inc := h.only(t); inc.State != StateReportOnly || h.ledger.got[0].State != contract.OutcomeReportOnly {
		t.Fatalf("%s %+v", inc.State, h.ledger.got)
	}

	// held by the proposer (rate limit) → proposed, retried
	h = newHarness(t, Options{})
	h.prop.held = "rate limited"
	h.fire("FactoryHotKeySkew")
	h.once(t)
	if inc := h.only(t); inc.State != StateProposed {
		t.Fatal(inc.State)
	}
	h.prop.held = ""
	h.once(t)
	if inc := h.only(t); inc.State != StatePROpen {
		t.Fatal(inc.State)
	}

	// no-fix: resolved when the alert is gone
	h = newHarness(t, Options{})
	now := h.clock.t
	h.store.inc["inc-x"] = port.Incident{ID: "inc-x", State: StateNoFix, Symptom: contract.Symptom{Fingerprint: "fp-x", Source: "prometheus-alerts"}, CreatedAt: now}
	h.fire()
	h.once(t)
	if inc := h.store.inc["inc-x"]; inc.State != StateResolved || inc.Outcome.State != contract.OutcomeNoFix {
		t.Fatalf("%+v", inc)
	}
}

func TestWebhookInbox(t *testing.T) {
	h := newHarness(t, Options{})
	h.fire()
	sy, _ := mustMapper(t).Symptom("alertmanager", map[string]string{"alertname": "FactoryHotKeyLockWait", "api": api}, nil, h.clock.t, nil)
	if err := h.s.Accept(context.Background(), []contract.Symptom{sy}); err != nil {
		t.Fatal(err)
	}
	if r := h.once(t); len(r.Opened) != 1 {
		t.Fatalf("%+v", r)
	}
}

func mustMapper(t *testing.T) *intake.Mapper {
	m, err := intake.NewMapper(intake.MappingConfig{Rules: []intake.AlertRule{{Alert: "FactoryHotKeyLockWait", Kind: "hotkey-skew"}}})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestConfigAndBuild(t *testing.T) {
	dir := t.TempDir()
	cfg := `
sources:
  prometheus: {type: prometheus, url: "http://kps-prometheus.monitoring:9090", timeout: 10s}
rules: [` + abs(t, "../../rules") + `]
intake:
  alerts:
    source: prometheus
    dedupe: kind
    rules:
      - {alert: FactoryHotKeySkew, kind: hotkey-skew}
      - {alert: ErrorBudgetBurn, match: {sli: ".*latency.*"}, kind: latency-burn}
  review: {every: 30d}
manifests:
  - {file: ` + abs(t, "../context/factorymanifest/testdata/manifest.json") + `, repo: inventory, project_dir: inventory}
repos:
  inventory: {forge: localgit, path: /var/lib/remedy/repos/inventory}
limits: {prs_per_repo_per_day: 3}
live_after: 10m
lab: true
data_class: synthetic
verify: {hold: 5m, within: 2h}
state: state
fixers: {api-factory: {command: remedy-fixer-api-factory}}
`
	p := filepath.Join(dir, "remedy.yaml")
	if err := os.WriteFile(p, []byte(withMode(cfg)), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.Extra["fixers"] == nil || c.Repos["inventory"].Forge != "localgit" || time.Duration(c.Verify.Hold) != 5*time.Minute {
		t.Fatalf("%+v", c)
	}
	if _, err := Build(c, Wiring{}, nil); err == nil || !strings.Contains(err.Error(), "not wired") {
		t.Fatalf("want not wired, got %v", err)
	}
	h := newHarness(t, Options{})
	b, err := Build(c, Wiring{
		Store:    func(*Config) (port.Store, error) { return h.store, nil },
		Forge:    func(*Config) (port.Forge, error) { return h.forge, nil },
		Proposer: func(*Config, port.Store, port.Forge, port.Sources) (Proposer, error) { return h.prop, nil },
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if b.Webhook == nil || len(b.Server.d.Scanners) != 2 || b.Server.o.LiveAfter != 10*time.Minute {
		t.Fatalf("%+v", b.Server.d)
	}
	if _, err := os.Stat(filepath.Join(dir, "state")); err == nil {
		t.Log("state dir created lazily")
	}

	bad := strings.Replace(cfg, "live_after: 10m", "live_after: soon", 1)
	_ = os.WriteFile(p, []byte(bad), 0o644)
	if _, err := LoadConfig(p); err == nil {
		t.Fatal("bad live_after accepted")
	}
	bad = strings.Replace(cfg, "source: prometheus\n    dedupe", "source: thanos\n    dedupe", 1)
	_ = os.WriteFile(p, []byte(bad), 0o644)
	if _, err := LoadConfig(p); err == nil {
		t.Fatal("unknown alerts source accepted")
	}
}

func abs(t *testing.T, p string) string {
	a, err := filepath.Abs(p)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestExampleConfigLoads(t *testing.T) {
	c, err := LoadConfig("../../deploy/remedy.pr.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if c.Intake.Alerts == nil || len(c.Intake.Alerts.Rules) != 4 || c.Manifests[0].Namespace != "shop" {
		t.Fatalf("%+v", c)
	}
}

func TestReportOnlyExampleConfigLoads(t *testing.T) {
	c, err := LoadConfig("../../deploy/remedy.report-only.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !c.ReportOnly() || c.AI == nil || c.AI.Model == "" || len(c.Intake.Alerts.Presets) != 3 {
		t.Fatalf("%+v", c)
	}
	if _, err := intake.NewMapper(c.Intake.Alerts.MappingConfig); err != nil {
		t.Fatal(err)
	}
}

// Settle: a fresh alert waits; one that still fires after the settle time is diagnosed.
func TestSettleWaitsBeforeDiagnosis(t *testing.T) {
	h := newHarness(t, Options{Settle: 10 * time.Minute})
	h.fire("FactoryHotKeySkew")
	h.once(t)
	if inc := h.only(t); inc.State != StateOpen || inc.Diagnosis != nil {
		t.Fatalf("diagnosed before settling: %s", inc.State)
	}
	h.clock.add(11 * time.Minute)
	h.once(t)
	if inc := h.only(t); inc.State == StateOpen || inc.Diagnosis == nil {
		t.Fatalf("not diagnosed after settling: %s", inc.State)
	}
}

// An alert that clears before it is diagnosed closes without a diagnosis, a ledger entry or a report.
func TestClearedBeforeDiagnosisIsNotDiagnosed(t *testing.T) {
	h := newHarness(t, Options{Settle: 10 * time.Minute, ReportOnly: true})
	h.fire("FactoryHotKeySkew")
	h.once(t)
	h.clock.add(5 * time.Minute)
	h.fire() // cleared
	r := h.once(t)
	inc := h.only(t)
	if inc.State != StateResolved || inc.Diagnosis != nil || len(h.ledger.got) != 0 || len(r.Reports) != 0 {
		t.Fatalf("state %s diag %v ledger %d reports %v", inc.State, inc.Diagnosis, len(h.ledger.got), r.Reports)
	}
	if len(r.Skipped) != 1 || !strings.Contains(r.Skipped[0], "诊断前告警已恢复") {
		t.Fatalf("skipped %v", r.Skipped)
	}
}
