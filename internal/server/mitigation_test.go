package server

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/context/recentchange"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/propose"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
	"github.com/MIERAI/remedy-platform/internal/verify"
)

// prForge: a forge whose Open works (PRs by branch), for the real proposer.
type prForge struct {
	mu     sync.Mutex
	n      int
	prs    map[string]port.PR // id → PR
	titles map[string]string
	bodies map[string]string
}

func newPRForge() *prForge {
	return &prForge{prs: map[string]port.PR{}, titles: map[string]string{}, bodies: map[string]string{}}
}

func (f *prForge) Open(_ context.Context, repo, branch, title, body, _ string) (port.PR, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	pr := port.PR{ID: fmt.Sprint(f.n), URL: fmt.Sprintf("local://%s/%d", repo, f.n), Repo: repo, Branch: branch, State: "open"}
	f.prs[pr.ID], f.titles[pr.ID], f.bodies[pr.ID] = pr, title, body
	return pr, nil
}
func (f *prForge) Get(_ context.Context, _, id string) (port.PR, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	pr, ok := f.prs[id]
	if !ok {
		return port.PR{}, fmt.Errorf("no PR %s", id)
	}
	return pr, nil
}
func (f *prForge) FindByBranch(_ context.Context, _, branch string) (*port.PR, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, pr := range f.prs {
		if pr.Branch == branch {
			pr := pr
			return &pr, nil
		}
	}
	return nil, nil
}
func (f *prForge) Comment(context.Context, string, string, string) error { return nil }
func (f *prForge) Checkout(context.Context, string) (string, error)      { return "", nil }
func (f *prForge) set(id, state string, at time.Time, reason string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	pr := f.prs[id]
	pr.State, pr.Reason = state, reason
	switch state {
	case "merged":
		pr.MergedAt = &at
	case "closed":
		pr.ClosedAt = &at
	}
	f.prs[id] = pr
}

type recFixer struct{ applied []contract.FixSpec }

func (f *recFixer) Capabilities(context.Context, string) ([]string, error) { return nil, nil }
func (f *recFixer) Apply(_ context.Context, _, _ string, _ contract.Target, c contract.FixSpec) (contract.PluginResponse, error) {
	f.applied = append(f.applied, c)
	return contract.PluginResponse{Schema: contract.SchemaPlugin, OK: true, Summary: "回滚 8583a3a → 1111111"}, nil
}

// pods: kube-state-metrics as the recentchange provider sees it.
type pods struct{ current, window []prometheus.Sample }

func (p pods) Vector(_ context.Context, expr string, _ time.Time) ([]prometheus.Sample, error) {
	if strings.HasPrefix(expr, "min by") {
		return p.current, nil
	}
	if strings.HasPrefix(expr, "count_over_time(") || strings.HasPrefix(expr, "max_over_time(timestamp(") {
		// health of every image: ready for an hour, until shortly before the symptom
		var out []prometheus.Sample
		for _, w := range p.window {
			v := 60.0
			if strings.HasPrefix(expr, "max_over_time") {
				v = float64(time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC).Unix())
			}
			out = append(out, prometheus.Sample{Labels: map[string]string{"image": w.Labels["image"]}, Value: v})
		}
		return out, nil
	}
	return p.window, nil
}

type mitHarness struct {
	s      *Server
	store  *memStore
	forge  *prForge
	fixer  *recFixer
	ledger *fakeLedger
	prom   *promFake
	clock  *clock
}

const burning = `ALERTS{alertname="ErrorBudgetBurn",alertstate="firing",slo="storefront-api-availability"}`

var t9 = time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)

func newMitHarness(t *testing.T, opts Options) *mitHarness {
	t.Helper()
	h := &mitHarness{store: newStore(), forge: newPRForge(), fixer: &recFixer{}, ledger: &fakeLedger{},
		prom: &promFake{values: map[string]*float64{burning: fp(1)}}, clock: &clock{t: t9.Add(10 * time.Minute)}}
	srcs := Sources{"prometheus": h.prom}
	diag, err := RuleEngine(&Config{Rules: []string{"../../rules"}}, srcs)
	if err != nil {
		t.Fatal(err)
	}
	k8s := pods{ // api: 1111111 until 09:00, then 8583a3a; the symptom starts 09:04
		current: []prometheus.Sample{{Labels: map[string]string{"container": "api", "image": "ghcr.io/example/storefront-api:8583a3a"}, Value: float64(t9.Unix())}},
		window: []prometheus.Sample{{Labels: map[string]string{"container": "api", "image": "ghcr.io/example/storefront-api:1111111"}, Value: 1},
			{Labels: map[string]string{"container": "api", "image": "ghcr.io/example/storefront-api:8583a3a"}, Value: 1}},
	}
	p := &propose.Proposer{Store: h.store, Forge: h.forge, Fixer: h.fixer, Now: h.clock.now}
	h.s, err = New(Deps{
		Context:   []port.ContextProvider{recentchange.New(k8s, 0)},
		Diagnoser: diag, Proposer: &ProposeAdapter{P: p}, Forge: h.forge, Store: h.store, Ledger: h.ledger,
		Verifier: &verify.Verifier{Sources: srcs, Hold: verify.NewMemHold(), Now: h.clock.now},
		Reporter: &MarkdownReporter{Dir: t.TempDir()},
		Now:      h.clock.now,
	}, opts)
	if err != nil {
		t.Fatal(err)
	}
	h.s.Accept(context.Background(), []contract.Symptom{{Schema: contract.SchemaSymptom, ID: "sym-api", Fingerprint: "slo/storefront-api-availability",
		Kind: "availability-burn", Source: "alertmanager", StartsAt: t9.Add(4 * time.Minute), Summary: "ErrorBudgetBurn storefront-api-availability",
		Target: contract.Target{Kind: "k8s-workload", Namespace: "storefront-prod", Name: "api", Repo: "/r"},
		Labels: map[string]string{"alertname": "ErrorBudgetBurn", "slo": "storefront-api-availability"}}})
	return h
}

func (h *mitHarness) once(t *testing.T) Report {
	t.Helper()
	r, err := h.s.Once(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Errors) > 0 {
		t.Fatalf("errors: %v", r.Errors)
	}
	return r
}

func (h *mitHarness) only(t *testing.T) port.Incident {
	t.Helper()
	if len(h.store.inc) != 1 {
		t.Fatalf("want 1 incident, have %d", len(h.store.inc))
	}
	for _, i := range h.store.inc {
		return i
	}
	panic("unreachable")
}

// mitigatedPR: drive the scenario to the merged, live rollback PR.
func (h *mitHarness) rollbackPR(t *testing.T) port.Incident {
	t.Helper()
	r := h.once(t)
	inc := h.only(t)
	if len(r.PRs) != 1 || inc.State != StatePROpen || inc.Proposal == nil || inc.Proposal.Track != contract.TrackMitigation {
		t.Fatalf("pass 1: %+v state=%s proposal=%+v diag=%+v", r, inc.State, inc.Proposal, inc.Diagnosis)
	}
	if d := inc.Diagnosis; d.Rule != "deploy-regression-rollback" || d.Conclusion.Layer != contract.L3Code {
		t.Fatalf("diagnosis %+v", d)
	}
	ch := h.fixer.applied[0]
	if ch.Op != "rollback" || ch.Fields["from"] != "8583a3a" || ch.Fields["to"] != "1111111" || ch.Fields[propose.TrackField] != contract.TrackMitigation {
		t.Fatalf("applied %+v", ch)
	}
	if title := h.forge.titles[inc.PR.ID]; !strings.HasPrefix(title, "[remedy] 止血 storefront-prod/api: 回滚容器 api 的镜像(8583a3a → 1111111)") {
		t.Fatal(title)
	}
	if body := h.forge.bodies[inc.PR.ID]; !strings.Contains(body, "之后 240 秒开始") || !strings.Contains(body, "这是止血, 不是根因修法") {
		t.Fatal(body)
	}
	if v := inc.Proposal.Verify; v == nil || !v.Mitigation || v.Within != "2h" || v.Hold != "15m" {
		t.Fatalf("verify %+v", v)
	}
	return inc
}

// Deploy-induced fault (design §6.7): rollout → symptom 4 minutes later → rollback PR (mitigation
// track) → merged → service back for 15 minutes → mitigated (never resolved) → the root track goes on
// with the same diagnosis: L3 code → report-only with the issue draft. Two outcomes, one per track.
func TestScenarioRollbackThenRoot(t *testing.T) {
	h := newMitHarness(t, Options{})
	inc := h.rollbackPR(t)

	h.clock.add(5 * time.Minute)
	h.forge.set(inc.PR.ID, "merged", h.clock.t, "")
	h.once(t) // merged, live at merge
	h.prom.set(burning, fp(0))
	h.once(t) // verifying: holds since now
	if inc = h.only(t); inc.State != StateVerifying {
		t.Fatalf("state %s", inc.State)
	}
	h.clock.add(16 * time.Minute)
	r := h.once(t)
	inc = h.only(t)
	if len(r.Outcomes) != 1 || r.Outcomes[0].State != contract.OutcomeMitigated || r.Outcomes[0].Track != contract.TrackMitigation || r.Outcomes[0].Op != "gitops/rollback" {
		t.Fatalf("mitigation outcome %+v", r.Outcomes)
	}
	if inc.State != StateDiagnosed || inc.Diagnosis == nil || inc.Proposal != nil || len(inc.PreviousFixes) != 0 ||
		len(inc.Tried) != 1 || inc.Tried[0].Track != contract.TrackMitigation {
		t.Fatalf("after mitigation: state=%s tried=%+v prev=%v", inc.State, inc.Tried, inc.PreviousFixes)
	}

	// next pass: the root track — code level, so a report with the issue draft; no second PR
	r = h.once(t)
	inc = h.only(t)
	if inc.State != StateReportOnly || len(r.PRs) != 0 || h.forge.n != 1 {
		t.Fatalf("root: state=%s %+v", inc.State, r)
	}
	o := inc.Outcome
	if o.State != contract.OutcomeReportOnly || o.Track != "" || !strings.Contains(o.Note, "已止血(gitops rollback → mitigated)") ||
		!strings.Contains(o.Note, "代码层的问题不开 PR") || !strings.Contains(o.Note, "已回滚到 ghcr.io/example/storefront-api:1111111 止血") {
		t.Fatalf("root outcome %+v", o)
	}
	if len(h.ledger.got) != 2 || h.ledger.got[0].LedgerKey() == h.ledger.got[1].LedgerKey() {
		t.Fatalf("ledger %+v", h.ledger.got)
	}
}

// A rejected rollback PR does not end the incident: rejection memory, then the root track.
func TestScenarioRollbackRejected(t *testing.T) {
	h := newMitHarness(t, Options{})
	inc := h.rollbackPR(t)
	h.clock.add(time.Minute)
	h.forge.set(inc.PR.ID, "closed", h.clock.t, "这次不回滚, 直接修")
	r := h.once(t)
	inc = h.only(t)
	if len(r.Outcomes) != 1 || r.Outcomes[0].State != contract.OutcomeRejected || r.Outcomes[0].Track != contract.TrackMitigation {
		t.Fatalf("outcomes %+v", r.Outcomes)
	}
	if h.store.rej[r.Outcomes[0].Proposal] != "这次不回滚, 直接修" {
		t.Fatalf("rejection memory %v", h.store.rej)
	}
	if inc.State != StateDiagnosed || len(inc.Tried) != 1 || inc.Tried[0].Outcome != contract.OutcomeRejected {
		t.Fatalf("state=%s tried=%+v", inc.State, inc.Tried)
	}
	// next pass: the root track
	r = h.once(t)
	if inc = h.only(t); inc.State != StateReportOnly || len(r.Outcomes) != 1 || r.Outcomes[0].Track != "" || h.forge.n != 1 {
		t.Fatalf("state=%s %+v", inc.State, r.Outcomes)
	}
}

// A rollback that does not bring the service back: the diagnosis is redone (the timing alone was
// misleading); no second mitigation, and it does not use up a root-fix attempt.
func TestScenarioRollbackNotEffective(t *testing.T) {
	h := newMitHarness(t, Options{})
	inc := h.rollbackPR(t)
	h.forge.set(inc.PR.ID, "merged", h.clock.t, "")
	h.once(t)
	h.clock.add(2*time.Hour + time.Minute) // still burning past the 2h window
	r := h.once(t)
	inc = h.only(t)
	if len(r.Outcomes) != 1 || r.Outcomes[0].State != contract.OutcomeNotEffective || r.Outcomes[0].Track != contract.TrackMitigation {
		t.Fatalf("%+v", r.Outcomes)
	}
	if inc.State != StateDiagnosing || len(inc.PreviousFixes) != 0 || len(inc.Tried) != 1 {
		t.Fatalf("state=%s prev=%v tried=%v", inc.State, inc.PreviousFixes, inc.Tried)
	}
	h.once(t) // re-diagnosed (the rule still matches) → root track only
	h.once(t)
	if inc = h.only(t); inc.State != StateReportOnly || h.forge.n != 1 {
		t.Fatalf("state=%s PRs=%d outcome=%+v", inc.State, h.forge.n, inc.Outcome)
	}
	if !strings.Contains(inc.Symptom.Annotations[contract.AnnotationTried], `"track":"mitigation"`) {
		t.Fatalf("re-diagnosis did not see the tried mitigation: %v", inc.Symptom.Annotations)
	}
}

// Report-only mode: the report shows the mitigation that would be proposed first, and the recent change.
func TestReportShowsMitigation(t *testing.T) {
	h := newMitHarness(t, Options{ReportOnly: true})
	r := h.once(t)
	if len(r.Reports) != 1 || h.forge.n != 0 {
		t.Fatalf("%+v", r)
	}
	md := RenderReport(h.only(t), nil)
	for _, s := range []string{"**第一步：止血**", "`gitops/rollback`（container=api，from=8583a3a，to=1111111）", "最近变更",
		"ghcr.io/example/storefront-api:1111111 -> ghcr.io/example/storefront-api:8583a3a", "**第二步：根因修法**", "== 0 持续 15m"} {
		if !strings.Contains(md, s) {
			t.Errorf("report lacks %q:\n%s", s, md)
		}
	}
}

func TestMitigationConfig(t *testing.T) {
	c, err := LoadConfig(writeConfig(t, `
recent_change: {source: prometheus, lookback: 1h}
verify:
  mitigation:
    "*": {source: prometheus, query: 'max(ALERTS{alertname="$label_alertname"}) or vector(0)', expect: '== 0'}
    rollback: {source: prometheus, query: 'up', expect: '== 1', within: 1h, hold: 10m}
`))
	if err != nil {
		t.Fatal(err)
	}
	if c.RecentChange.Lookback != Duration(time.Hour) || len(c.Verify.Mitigation) != 2 {
		t.Fatalf("%+v", c)
	}
	for body, want := range map[string]string{
		"recent_change: {source: nope}": "recent_change.source",
		"verify: {mitigation: {set-probe: {source: prometheus, query: up, expect: '== 1'}}}":     "not a mitigation op",
		"verify: {mitigation: {rollback: {source: prometheus, query: 'x[2h]', expect: '== 1'}}}": "within",
		"verify: {mitigation: {rollback: {source: other, query: up, expect: '== 1'}}}":           "is not a source",
		"verify: {mitigation: {scale-out: {source: prometheus, query: up, expect: 'about 1'}}}":  "expect",
	} {
		if _, err := LoadConfig(writeConfig(t, body+"\n")); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", body, err, want)
		}
	}
}
