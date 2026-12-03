package verify

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
)

type fakeSrc struct {
	val   *float64
	err   error
	query string
}

func (f *fakeSrc) Name() string { return "prometheus" }
func (f *fakeSrc) Query(_ context.Context, q port.Query) (port.Result, error) {
	f.query = q.Expr
	return port.Result{Value: f.val}, f.err
}

type reg map[string]port.Source

func (r reg) Get(n string) (port.Source, bool) { s, ok := r[n]; return s, ok }

func f(x float64) *float64 { return &x }

type clock struct{ t time.Time }

func (c *clock) now() time.Time      { return c.t }
func (c *clock) add(d time.Duration) { c.t = c.t.Add(d) }

var live = time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)

func incident() port.Incident {
	l := live
	merged := live.Add(-10 * time.Minute)
	return port.Incident{
		ID:    "inc-1",
		State: StateMerged,
		Symptom: contract.Symptom{Target: contract.Target{API: "inventory.consume-stock", Namespace: "remedy-lab",
			Labels: map[string]string{"procedure": "/inventory.inventory.v1.InventoryService/ConsumeStock"}}},
		Proposal: &contract.Proposal{ID: "hotspot-row-lock/inventory.consume-stock/2f9a", Category: "hotspot", Layer: contract.L2Spec,
			Diagnosis: contract.DiagnosisRef{By: "rule", Rule: "hotspot-row-lock"},
			Verify: &contract.VerifySpec{Source: "prometheus", Expect: "< 0.5", Within: "7d", Hold: "1h",
				Query: `histogram_quantile(0.99, sum by (le) (rate(rpc_request_duration_seconds_bucket{procedure="$label_procedure",namespace="$namespace"}[10m])))`}},
		PR:     &port.PR{ID: "3", URL: "local://inventory/3", State: "merged", MergedAt: &merged},
		LiveAt: &l,
	}
}

func setup(val *float64) (*Verifier, *fakeSrc, *clock) {
	src := &fakeSrc{val: val}
	c := &clock{t: live.Add(time.Minute)}
	return &Verifier{Sources: reg{"prometheus": src}, Hold: NewMemHold(), Now: c.now}, src, c
}

func TestResolvedAfterHold(t *testing.T) {
	v, src, c := setup(f(0.08))
	inc := incident()
	d, err := v.Check(context.Background(), inc)
	if err != nil {
		t.Fatal(err)
	}
	if !d.Changed || d.Incident.State != StateVerifying || d.Outcome != nil || !d.Holds {
		t.Fatalf("first check: %+v", d)
	}
	want := `histogram_quantile(0.99, sum by (le) (rate(rpc_request_duration_seconds_bucket{procedure="/inventory.inventory.v1.InventoryService/ConsumeStock",namespace="remedy-lab"}[10m])))`
	if src.query != want {
		t.Fatalf("templated query %s", src.query)
	}
	inc = d.Incident
	c.add(59 * time.Minute)
	if d, _ = v.Check(context.Background(), inc); d.Outcome != nil {
		t.Fatal("resolved before the hold")
	}
	c.add(time.Minute)
	d, _ = v.Check(context.Background(), inc)
	if d.Outcome == nil || d.Outcome.State != contract.OutcomeResolved || d.Incident.State != StateResolved {
		t.Fatalf("want resolved: %+v", d)
	}
	o := d.Outcome
	if o.Proposal != inc.Proposal.ID || o.By != "rule" || o.Category != "hotspot" || o.VerifiedAt == nil || o.MergedAt == nil || *o.Observed != 0.08 || o.PR != "local://inventory/3" {
		t.Fatalf("outcome %+v", o)
	}
}

func TestHoldBrokenRestarts(t *testing.T) {
	v, src, c := setup(f(0.1))
	inc := incident()
	d, _ := v.Check(context.Background(), inc)
	inc = d.Incident
	c.add(50 * time.Minute)
	src.val = f(0.9) // breaks
	if d, _ = v.Check(context.Background(), inc); d.Holds || d.Outcome != nil {
		t.Fatalf("%+v", d)
	}
	src.val = f(0.1)
	c.add(10 * time.Minute)
	_, _ = v.Check(context.Background(), inc)
	c.add(30 * time.Minute)
	if d, _ = v.Check(context.Background(), inc); d.Outcome != nil {
		t.Fatal("hold must restart after a break")
	}
	c.add(30 * time.Minute)
	if d, _ = v.Check(context.Background(), inc); d.Outcome == nil || d.Outcome.State != contract.OutcomeResolved {
		t.Fatalf("%+v", d)
	}
}

func TestNotEffective(t *testing.T) {
	v, _, c := setup(f(1.8))
	inc := incident()
	d, _ := v.Check(context.Background(), inc)
	inc = d.Incident
	c.add(7*24*time.Hour + time.Minute)
	d, _ = v.Check(context.Background(), inc)
	if d.Outcome == nil || d.Outcome.State != contract.OutcomeNotEffective {
		t.Fatalf("%+v", d)
	}
	in := d.Incident
	if in.State != StateDiagnosing || len(in.PreviousFixes) != 1 || in.PreviousFixes[0] != "hotspot-row-lock/inventory.consume-stock/2f9a" ||
		in.Proposal != nil || in.PR != nil || in.LiveAt != nil || in.Diagnosis != nil {
		t.Fatalf("reopened %+v", in)
	}
}

func TestHoldMustFinishBeforeDeadline(t *testing.T) {
	v, src, c := setup(f(0.9))
	inc := incident()
	inc.Proposal.Verify.Within = "2h"
	d, _ := v.Check(context.Background(), inc)
	inc = d.Incident
	c.add(90 * time.Minute) // live+91m: starts holding, needs until live+151m > deadline live+120m
	src.val = f(0.1)
	if d, _ = v.Check(context.Background(), inc); d.Outcome != nil {
		t.Fatal(d.Outcome)
	}
	c.add(time.Hour)
	if d, _ = v.Check(context.Background(), inc); d.Outcome == nil || d.Outcome.State != contract.OutcomeNotEffective {
		t.Fatalf("%+v", d)
	}
}

func TestNoDataAndQueryErrors(t *testing.T) {
	v, src, c := setup(nil)
	inc := incident()
	d, err := v.Check(context.Background(), inc)
	if err != nil || d.Holds || d.Note != "no data" {
		t.Fatalf("%+v %v", d, err)
	}
	inc = d.Incident
	src.val = f(0.1)
	_, _ = v.Check(context.Background(), inc)
	c.add(30 * time.Minute)
	src.err = errors.New("prometheus down") // does not break the hold
	if d, err = v.Check(context.Background(), inc); err != nil || d.Outcome != nil {
		t.Fatalf("%+v %v", d, err)
	}
	src.err = nil
	c.add(30 * time.Minute)
	if d, _ = v.Check(context.Background(), inc); d.Outcome == nil || d.Outcome.State != contract.OutcomeResolved {
		t.Fatalf("%+v", d)
	}
}

func TestNotDueAndOverrides(t *testing.T) {
	v, _, c := setup(f(0.1))
	inc := incident()
	future := c.t.Add(time.Hour)
	inc.LiveAt = &future
	if d, _ := v.Check(context.Background(), inc); d.Changed {
		t.Fatal("not live yet")
	}
	inc.LiveAt = nil
	if d, _ := v.Check(context.Background(), inc); d.Changed {
		t.Fatal("no LiveAt")
	}
	inc = incident()
	v.HoldOverride = 2 * time.Minute
	d, _ := v.Check(context.Background(), inc)
	c.add(2 * time.Minute)
	if d, _ = v.Check(context.Background(), d.Incident); d.Outcome == nil {
		t.Fatal("hold override ignored")
	}
	inc = incident()
	inc.Proposal.Verify = nil
	if _, err := v.Check(context.Background(), inc); err == nil {
		t.Fatal("missing spec accepted")
	}
	inc = incident()
	inc.Proposal.Verify.Source = "loki"
	if _, err := v.Check(context.Background(), inc); err == nil {
		t.Fatal("unknown source accepted")
	}
}

func TestFileHoldSurvivesRestart(t *testing.T) {
	p := filepath.Join(t.TempDir(), "state", "hold.json")
	h, err := OpenFileHold(p)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 16, 1, 0, 0, 0, time.UTC)
	if err := h.Set("inc-1", at); err != nil {
		t.Fatal(err)
	}
	h2, err := OpenFileHold(p)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := h2.Get("inc-1"); !ok || !got.Equal(at) {
		t.Fatal("not persisted")
	}
	_ = h2.Clear("inc-1")
	h3, _ := OpenFileHold(p)
	if _, ok := h3.Get("inc-1"); ok {
		t.Fatal("clear not persisted")
	}
}

func TestParseDurationAndHolds(t *testing.T) {
	for in, want := range map[string]time.Duration{"7d": 7 * 24 * time.Hour, "1w": 7 * 24 * time.Hour, "1d12h": 36 * time.Hour, "90m": 90 * time.Minute, "0.5d": 12 * time.Hour} {
		if got, err := ParseDuration(in); err != nil || got != want {
			t.Errorf("%s: %v %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "d", "7x", "abc"} {
		if _, err := ParseDuration(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	cases := []struct {
		v      float64
		expect string
		want   bool
	}{{0.4, "< 0.5", true}, {0.5, "< 0.5", false}, {0.5, "<=0.5", true}, {0.93, ">= 0.8", true}, {0, "== 0", true}, {1, "!= 0", true}, {2, "> 1e0", true}}
	for _, c := range cases {
		got, _, err := Holds(f(c.v), c.expect)
		if err != nil || got != c.want {
			t.Errorf("%v %s: %v %v", c.v, c.expect, got, err)
		}
	}
	if _, _, err := Holds(f(1), "about 1"); err == nil {
		t.Fatal("bad expect accepted")
	}
}

func TestTemplate(t *testing.T) {
	s := contract.Symptom{Target: contract.Target{API: "a.b", Namespace: "ns", Name: "svc", Labels: map[string]string{"procedure": "/x.v1.S/B"}}, Labels: map[string]string{"slo": "lat"}}
	got := Template(`f{api="$api",namespace="$namespace",name="$name",p="$label_procedure",slo="$label_slo",x="$label_missing"}`, s)
	want := `f{api="a.b",namespace="ns",name="svc",p="/x.v1.S/B",slo="lat",x="$label_missing"}`
	if got != want {
		t.Fatalf("%s", got)
	}
}

// a source answering per query: the symptom query and the cause query get different values.
type multiSrc map[string]*float64

func (m multiSrc) Name() string { return "prometheus" }
func (m multiSrc) Query(_ context.Context, q port.Query) (port.Result, error) {
	return port.Result{Value: m[q.Name]}, nil
}

// leakIncident: memory leak "fixed" by raising the limit. Symptom (OOM restarts) gone for a while,
// cause signal (heap growth rate) unchanged.
func leakIncident(mitigation bool) port.Incident {
	inc := incident()
	inc.Proposal = &contract.Proposal{ID: "resource_limit_misconfiguration/app/aa11", Category: "resource_limit_misconfiguration",
		Layer: contract.L1Config, Cause: "limit too small",
		Change: contract.FixSpec{Plugin: "gitops", Op: "set", File: "deploy.yaml", Path: "resources.limits.memory", Value: "1Gi"},
		Verify: &contract.VerifySpec{Source: "prometheus", Query: "oom_restarts", Expect: "== 0", Within: "1d", Hold: "1h",
			Cause:      &contract.VerifyCheck{Source: "prometheus", Query: "heap_growth_per_hour", Expect: "< 1e7"},
			Mitigation: mitigation}}
	return inc
}

func runUntilDecided(t *testing.T, v *Verifier, c *clock, inc port.Incident, step time.Duration, max int) Decision {
	t.Helper()
	for i := 0; i < max; i++ {
		d, err := v.Check(context.Background(), inc)
		if err != nil {
			t.Fatal(err)
		}
		if d.Outcome != nil {
			return d
		}
		inc = d.Incident
		c.add(step)
	}
	t.Fatal("no decision")
	return Decision{}
}

func TestCauseStillPresentIsMitigatedNotResolved(t *testing.T) {
	c := &clock{t: live.Add(time.Minute)}
	v := &Verifier{Sources: reg{"prometheus": multiSrc{"verify": f(0), "verify-cause": f(5e7)}}, Hold: NewMemHold(), Now: c.now}
	d := runUntilDecided(t, v, c, leakIncident(false), 30*time.Minute, 100)
	if d.Outcome.State != contract.OutcomeMitigated {
		t.Fatalf("outcome %s (%s), want mitigated", d.Outcome.State, d.Outcome.Note)
	}
	// decided only at the deadline: the cause might still recover until then
	if c.t.Before(live.Add(24 * time.Hour)) {
		t.Fatalf("decided at %s, before the deadline", c.t)
	}
	inc := d.Incident
	if inc.State != StateDiagnosing || len(inc.Tried) != 1 || inc.Tried[0].Outcome != contract.OutcomeMitigated ||
		inc.Tried[0].Change != "gitops set resources.limits.memory = 1Gi (deploy.yaml)" || inc.PreviousFixes[0] != "resource_limit_misconfiguration/app/aa11" {
		t.Fatalf("reopened incident %+v", inc)
	}
}

func TestSymptomAndCauseResolved(t *testing.T) {
	c := &clock{t: live.Add(time.Minute)}
	v := &Verifier{Sources: reg{"prometheus": multiSrc{"verify": f(0), "verify-cause": f(1e5)}}, Hold: NewMemHold(), Now: c.now}
	d := runUntilDecided(t, v, c, leakIncident(false), 30*time.Minute, 100)
	if d.Outcome.State != contract.OutcomeResolved {
		t.Fatalf("outcome %s (%s)", d.Outcome.State, d.Outcome.Note)
	}
}

func TestMitigationNeverResolves(t *testing.T) {
	c := &clock{t: live.Add(time.Minute)}
	// even with a healthy cause signal, a mitigation fix ends as mitigated once the symptom has held
	v := &Verifier{Sources: reg{"prometheus": multiSrc{"verify": f(0), "verify-cause": f(1e5)}}, Hold: NewMemHold(), Now: c.now}
	d := runUntilDecided(t, v, c, leakIncident(true), 30*time.Minute, 100)
	if d.Outcome.State != contract.OutcomeMitigated || c.t.After(live.Add(2*time.Hour)) {
		t.Fatalf("outcome %s at %s", d.Outcome.State, c.t)
	}
}

func TestSymptomNeverGoneIsNotEffectiveEvenWithCause(t *testing.T) {
	c := &clock{t: live.Add(time.Minute)}
	v := &Verifier{Sources: reg{"prometheus": multiSrc{"verify": f(3), "verify-cause": f(5e7)}}, Hold: NewMemHold(), Now: c.now}
	d := runUntilDecided(t, v, c, leakIncident(false), 30*time.Minute, 100)
	if d.Outcome.State != contract.OutcomeNotEffective || d.Incident.Tried[0].Outcome != contract.OutcomeNotEffective {
		t.Fatalf("outcome %s", d.Outcome.State)
	}
}
