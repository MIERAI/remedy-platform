package server

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

// memStore: an in-memory port.Store.
type memStore struct {
	mu  sync.Mutex
	inc map[string]port.Incident
	rej map[string]string
}

func newStore() *memStore {
	return &memStore{inc: map[string]port.Incident{}, rej: map[string]string{}}
}

var final = map[string]bool{StateResolved: true, StateRejected: true, StateReportOnly: true, StateNotEffective: true}

func (m *memStore) PutIncident(_ context.Context, i port.Incident) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.inc[i.ID] = i
	return nil
}
func (m *memStore) GetIncident(_ context.Context, id string) (*port.Incident, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	i, ok := m.inc[id]
	if !ok {
		return nil, nil
	}
	return &i, nil
}
func (m *memStore) FindOpenByFingerprint(_ context.Context, fp string) (*port.Incident, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, i := range m.inc {
		if i.Symptom.Fingerprint == fp && !final[i.State] {
			i := i
			return &i, nil
		}
	}
	return nil, nil
}
func (m *memStore) ListByState(_ context.Context, states ...string) ([]port.Incident, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []port.Incident
	for _, i := range m.inc {
		for _, s := range states {
			if i.State == s {
				out = append(out, i)
			}
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out, nil
}
func (m *memStore) PutRejection(_ context.Context, id, reason string, _ []contract.Evidence, _ time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rej[id] = reason
	return nil
}
func (m *memStore) GetRejection(_ context.Context, id string) (string, []contract.Evidence, time.Time, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.rej[id]
	return r, nil, time.Time{}, ok, nil
}
func (m *memStore) CountPRsSince(context.Context, string, time.Time) (int, error) { return 0, nil }
func (m *memStore) Close() error                                                  { return nil }

// fakeForge: PRs whose state the test sets.
type fakeForge struct {
	mu  sync.Mutex
	prs map[string]port.PR
}

func (f *fakeForge) Open(context.Context, string, string, string, string, string) (port.PR, error) {
	return port.PR{}, fmt.Errorf("not used")
}
func (f *fakeForge) Get(_ context.Context, repo, id string) (port.PR, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	pr, ok := f.prs[repo+"#"+id]
	if !ok {
		return port.PR{}, fmt.Errorf("no PR %s#%s", repo, id)
	}
	return pr, nil
}
func (f *fakeForge) set(pr port.PR) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prs[pr.Repo+"#"+pr.ID] = pr
}
func (f *fakeForge) FindByBranch(context.Context, string, string) (*port.PR, error) { return nil, nil }
func (f *fakeForge) Comment(context.Context, string, string, string) error          { return nil }
func (f *fakeForge) Checkout(context.Context, string) (string, error)               { return "", nil }

// fakeProposer: builds the proposal from the diagnosis and "opens" a PR on the fake forge.
type fakeProposer struct {
	forge *fakeForge
	n     int
	held  string
	calls []port.Incident
}

func (p *fakeProposer) Propose(_ context.Context, inc port.Incident) (ProposeResult, error) {
	p.calls = append(p.calls, inc)
	d := inc.Diagnosis
	prop := &contract.Proposal{Schema: contract.SchemaProposal, ID: d.Conclusion.Category + "/" + inc.Symptom.Target.API + "/x",
		Incident: inc.ID, Diagnosis: contract.DiagnosisRef{By: d.By, Rule: d.Rule}, Category: d.Conclusion.Category,
		Layer: d.Conclusion.Layer, Cause: d.Conclusion.Cause, Target: inc.Symptom.Target, Change: *d.Fix, Verify: d.Verify,
		PreviousFixes: inc.PreviousFixes}
	if p.held != "" {
		return ProposeResult{Proposal: prop, Held: p.held}, nil
	}
	p.n++
	pr := port.PR{ID: fmt.Sprint(p.n), URL: fmt.Sprintf("local://%s/%d", inc.Symptom.Target.Repo, p.n), Repo: inc.Symptom.Target.Repo, Branch: "remedy/" + prop.ID, State: "open"}
	p.forge.set(pr)
	return ProposeResult{Proposal: prop, PR: &pr}, nil
}

type fakeLedger struct{ got []contract.Outcome }

func (l *fakeLedger) RecordOutcome(_ context.Context, o contract.Outcome, _ *contract.Case) (port.PR, error) {
	l.got = append(l.got, o)
	return port.PR{}, nil
}
func (l *fakeLedger) Outcomes(context.Context, string, string, int) ([]contract.Outcome, error) {
	return nil, nil
}

// promFake: answers port.Source queries by the first matching substring, and ALERTS vectors.
type promFake struct {
	mu     sync.Mutex
	values map[string]*float64 // substring of the query → value (nil = empty result)
	alerts []prometheus.Sample
	since  []prometheus.Sample
	asked  []string
}

func (p *promFake) Name() string { return "prometheus" }
func (p *promFake) Query(_ context.Context, q port.Query) (port.Result, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.asked = append(p.asked, q.Expr)
	keys := make([]string, 0, len(p.values))
	for k := range p.values {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(a, b int) bool { return len(keys[a]) > len(keys[b]) })
	for _, k := range keys {
		if strings.Contains(q.Expr, k) {
			v := p.values[k]
			if v == nil {
				return port.Result{}, nil
			}
			return port.Result{Value: v, Series: 1}, nil
		}
	}
	return port.Result{}, nil
}
func (p *promFake) Vector(_ context.Context, expr string, _ time.Time) ([]prometheus.Sample, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if strings.HasPrefix(expr, "ALERTS_FOR_STATE") {
		return p.since, nil
	}
	return p.alerts, nil
}
func (p *promFake) set(k string, v *float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.values[k] = v
}

func fp(x float64) *float64 { return &x }
