package server

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/MIERAI/remedy-platform/internal/context/alerthistory"
	"github.com/MIERAI/remedy-platform/internal/context/kubestate"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/intake"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/propose"
)

// Cascades (design §6.18): one fault in a namespace makes its callers alert too — an SLO burn per caller, each its
// own incident. Diagnosed in arrival order, the root incident waits behind its downstream ones, and each downstream
// diagnosis is a model run that can only find "the dependency is failing". Three things, none of which drops an
// incident:
//
//   - order: likely roots first — a symptom about the state of an object (crash loop, not ready, rollout / replicas,
//     failed job, target down) before a pure service-level symptom (SLO burn, SLI absent); a known dependency (an
//     earlier diagnosis put the cause in it) before its callers; earlier onset before later.
//   - hold: while a root candidate of the same namespace and time window is open (being diagnosed or fixed, not
//     yet resolved or mitigated), a pure service-level incident waits — at most HoldTimeout from its creation. When
//     its alert clears meanwhile it is closed as resolved by that root without a diagnosis; otherwise it is diagnosed
//     normally once the root is no longer open or the timeout passed.
//   - workers: up to Workers diagnoses at the same time (context + diagnoser); everything after the diagnosis
//     (ledger, reports, fixtures) is serialized, and proposals stay one at a time with a per-target lock.

// AnnotationHeldBy: the root incident a pure service-level incident was held for (set on its first hold).
const AnnotationHeldBy = "remedy.held_by"

// Cascade: Options.Cascade.
type Cascade struct {
	Hold        bool
	Window      time.Duration // root and held incident start within this of each other (default 15m)
	HoldTimeout time.Duration // a held incident is diagnosed after this long anyway (default 10m)
	BurstN      int           // service-level incidents in a namespace within Window that start the burst scan (default 3)
	// ExplainedTimeout: an incident explained by a root without a fix is diagnosed on its own after this long if its
	// alert still fires (default 30m; explained.go).
	ExplainedTimeout time.Duration
}

// CascadeConfig: remedy.yaml `cascade:`.
type CascadeConfig struct {
	Hold        *bool    `yaml:"hold,omitempty"` // default true
	Window      Duration `yaml:"window,omitempty"`
	HoldTimeout Duration `yaml:"hold_timeout,omitempty"`
	// ExplainedTimeout: see Cascade.ExplainedTimeout (default 30m).
	ExplainedTimeout Duration `yaml:"explained_timeout,omitempty"`
	// BurstScan: the burst scan (burst.go) — on by default with an alerts source; burst_scan: {off: true} turns it off.
	BurstScan *BurstScanConfig `yaml:"burst_scan,omitempty"`
}

// BurstScanConfig: cascade.burst_scan.
type BurstScanConfig struct {
	Off          bool    `yaml:"off,omitempty"`
	N            int     `yaml:"n,omitempty"`             // service-level incidents within cascade.window (default 3)
	CPUThrottled float64 `yaml:"cpu_throttled,omitempty"` // default 0.5
	MemoryNear   float64 `yaml:"memory_near,omitempty"`   // default 0.9
}

// DiagnosisConfig: remedy.yaml `diagnosis:`.
type DiagnosisConfig struct {
	// Workers: diagnoses run at the same time (default 1: one after the other).
	Workers int `yaml:"workers,omitempty"`
	// Rescan: while diagnoses run (and between passes of serve), re-scan the alerts this often (default 20s).
	Rescan Duration `yaml:"rescan,omitempty"`
	// PassMax: one pass diagnoses for at most this long (default 30m; a hard bound, also for `remedy once`): running
	// diagnoses are cancelled then and retried on the next pass.
	PassMax Duration `yaml:"pass_max,omitempty"`
}

const (
	defaultCascadeWindow = 15 * time.Minute
	defaultHoldTimeout   = 10 * time.Minute

	defaultExplainedTimeout = 30 * time.Minute
)

// options: the loop's cascade options from the config (hold on by default).
func (c CascadeConfig) options() Cascade {
	o := Cascade{Hold: c.Hold == nil || *c.Hold, Window: time.Duration(c.Window), HoldTimeout: time.Duration(c.HoldTimeout),
		ExplainedTimeout: time.Duration(c.ExplainedTimeout)}
	if b := c.BurstScan; b != nil {
		o.BurstN = b.N
	}
	if o.Window <= 0 {
		o.Window = defaultCascadeWindow
	}
	if o.HoldTimeout <= 0 {
		o.HoldTimeout = defaultHoldTimeout
	}
	return o
}

func (c *Config) checkCascade() error {
	if c.Diagnosis.Workers < 0 || c.Diagnosis.Workers > 16 {
		return fmt.Errorf("diagnosis.workers: %d (1–16)", c.Diagnosis.Workers)
	}
	if c.Diagnosis.Rescan < 0 || c.Diagnosis.PassMax < 0 || (c.Diagnosis.Rescan > 0 && time.Duration(c.Diagnosis.Rescan) < time.Second) {
		return fmt.Errorf("diagnosis.rescan / pass_max: must not be negative; rescan at least 1s")
	}
	if c.Cascade.Window < 0 || c.Cascade.HoldTimeout < 0 {
		return fmt.Errorf("cascade: window / hold_timeout must not be negative")
	}
	return nil
}

// stateKinds: symptoms about the state of an object — the likely root of a cascade.
var stateKinds = map[string]bool{
	intake.KindCrashLoop: true, intake.KindPodNotReady: true, intake.KindRolloutStuck: true, intake.KindJobFailed: true,
	intake.KindTargetDown: true, intake.KindVolumeFilling: true, intake.KindCPUThrottling: true, intake.KindNode: true,
	KindSaturation: true,
}

// serviceKinds: pure service-level symptoms — what a cascade adds downstream; only these are ever held.
var serviceKinds = map[string]bool{
	intake.KindLatencyBurn: true, intake.KindAvailabilityBurn: true, intake.KindProbeFailure: true,
	intake.KindFreshnessBurn: true, intake.KindSLIAbsent: true, intake.KindTrafficDrop: true, intake.KindConsumerLag: true,
}

// readinessOnly: a pod-not-ready incident whose pods all run and only fail readiness (intake fact) — it can be the
// effect of a failing dependency, so it is ordered and held like a service-level symptom.
func readinessOnly(inc port.Incident) bool {
	return inc.Symptom.Kind == intake.KindPodNotReady && inc.Symptom.Target.Labels[kubestate.LabelReadinessOnly] == "1"
}

// holdable: what waits behind an open root candidate.
func holdable(inc port.Incident) bool { return serviceKinds[inc.Symptom.Kind] || readinessOnly(inc) }

// rootCandidate: an incident whose symptom is an object's state, or whose diagnosis put the cause in another object
// (a dependency, a drifted object).
func rootCandidate(inc port.Incident) bool {
	if stateKinds[inc.Symptom.Kind] && !readinessOnly(inc) {
		return true
	}
	d := inc.Diagnosis
	return d != nil && d.Conclusion != nil && (d.Target != nil || d.Conclusion.Category == "config_drift")
}

// rootClass: 0 root candidate, 1 a chronic root candidate (alert history: fired most of the recent hours and did not
// get worse) or neither kind, 2 a pure service-level symptom, 3 a chronic one.
func rootClass(inc port.Incident) int {
	weak := alerthistory.Weak(inc.Symptom.Target.Labels)
	switch {
	case rootCandidate(inc) && !weak:
		return 0
	case holdable(inc) && weak:
		return 3
	case holdable(inc):
		return 2
	}
	return 1
}

func objKey(ns, name string) string { return ns + "/" + name }

// cascadeView: the incidents that matter for ordering and holding, read once per pass.
type cascadeView struct {
	holders []port.Incident // open root candidates
	byID    map[string]port.Incident
	deps    map[string]bool // ns/name of objects an earlier diagnosis put the cause in
}

// openRootStates: a root candidate in one of these is still being diagnosed or fixed.
// A report-only root (a conclusion without a landable fix) is open while its alert fires: report-only mode closes
// such incidents when the alert clears; in PR mode they stay report-only, so the latest scan decides.
func (s *Server) openRootStates() []string {
	return []string{StateOpen, StateDiagnosing, StateDiagnosed, StateProposed, StatePROpen, StateMerged, StateVerifying, StateNoFix, StateReportOnly}
}

// rootOpen: a root candidate in one of openRootStates still counts (a PR-mode report-only one only while it fires).
func (s *Server) rootOpen(inc port.Incident, sc alertScan) bool {
	if inc.State != StateReportOnly || s.o.ReportOnly || !fromCompleteScanner(inc.Symptom) {
		return true
	}
	return sc.scanned(s) && sc.active[inc.Symptom.Fingerprint]
}

func (s *Server) cascadeView(ctx context.Context, sc alertScan) (cascadeView, error) {
	v := cascadeView{deps: map[string]bool{}, byID: map[string]port.Incident{}}
	incs, err := s.d.Store.ListByState(ctx, s.openRootStates()...)
	if err != nil {
		return v, err
	}
	for _, inc := range incs {
		if !s.rootOpen(inc, sc) {
			continue
		}
		if d := inc.Diagnosis; d != nil && d.Target != nil && d.Target.Name != "" {
			ns := d.Target.Namespace
			if ns == "" {
				ns = inc.Symptom.Target.Namespace
			}
			v.deps[objKey(ns, d.Target.Name)] = true
		}
		// a root that was fixed or mitigated once (Tried) holds nothing any more: what still fires is re-checked
		// a chronic alert that did not get worse holds nothing: it was firing before the cascade started
		if rootCandidate(inc) && !alerthistory.Weak(inc.Symptom.Target.Labels) && inc.Symptom.Target.Namespace != "" &&
			len(inc.Tried) == 0 && len(inc.PreviousFixes) == 0 {
			v.holders = append(v.holders, inc)
			v.byID[inc.ID] = inc
		}
	}
	return v, nil
}

// order: likely roots first (see the package comment of this file). Stable for equal keys.
func (v cascadeView) order(todo []port.Incident) {
	dep := func(inc port.Incident) int {
		if v.deps[objKey(inc.Symptom.Target.Namespace, inc.Symptom.Target.Name)] {
			return 0
		}
		return 1
	}
	sort.SliceStable(todo, func(i, j int) bool {
		a, b := todo[i], todo[j]
		if ca, cb := rootClass(a), rootClass(b); ca != cb {
			return ca < cb
		}
		if da, db := dep(a), dep(b); da != db {
			return da < db
		}
		if !a.Symptom.StartsAt.Equal(b.Symptom.StartsAt) {
			return a.Symptom.StartsAt.Before(b.Symptom.StartsAt)
		}
		return a.ID < b.ID
	})
}

// holder: the open root candidate a pure service-level incident waits for ("" = diagnose it now).
func (s *Server) holder(v cascadeView, inc port.Incident, now time.Time) string {
	if now.Sub(inc.CreatedAt) >= s.o.Cascade.HoldTimeout {
		return ""
	}
	return s.openRoot(v, inc)
}

// openRoot: the open root candidate of the incident's namespace and window ("" = none), whatever the hold timeout.
func (s *Server) openRoot(v cascadeView, inc port.Incident) string {
	c := s.o.Cascade
	if !c.Hold || !holdable(inc) || len(inc.PreviousFixes) > 0 || len(inc.Tried) > 0 {
		return ""
	}
	ns := inc.Symptom.Target.Namespace
	if ns == "" {
		return ""
	}
	best := ""
	for _, h := range v.holders {
		if h.ID == inc.ID || h.Symptom.Target.Namespace != ns {
			continue
		}
		if d := h.Symptom.StartsAt.Sub(inc.Symptom.StartsAt); d > c.Window || d < -c.Window {
			continue
		}
		if best == "" || h.ID < best {
			best = h.ID
		}
	}
	return best
}

// resolvedNote: why an incident whose alert cleared before its diagnosis is closed.
func resolvedNote(inc port.Incident) string {
	if root := inc.Symptom.Annotations[AnnotationHeldBy]; root != "" {
		return i18n.T("srv.resolved-by-root", root)
	}
	return i18n.T("srv.resolved-before")
}

func (s *Server) workers() int {
	if s.o.Workers < 1 {
		return 1
	}
	return s.o.Workers
}

func (r *Report) merge(p Report) {
	r.Opened = append(r.Opened, p.Opened...)
	r.PRs = append(r.PRs, p.PRs...)
	r.Reports = append(r.Reports, p.Reports...)
	r.Outcomes = append(r.Outcomes, p.Outcomes...)
	r.Errors = append(r.Errors, p.Errors...)
	r.Skipped = append(r.Skipped, p.Skipped...)
	r.Fixtures = append(r.Fixtures, p.Fixtures...)
	r.Scans = append(r.Scans, p.Scans...)
	r.Gaps = append(r.Gaps, p.Gaps...)
	r.Held = append(r.Held, p.Held...)
	for k, v := range p.Incidents {
		if r.Incidents == nil {
			r.Incidents = map[string]string{}
		}
		r.Incidents[k] = v
	}
}

// targetLocks: one change in flight per object. An incident whose change would edit an object that another
// incident's open PR, merged or verifying change edits waits (stays diagnosed / proposed) until that one ends —
// two fixes on one workload at the same time make neither verifiable.
type targetLocks map[string]string // ns/name → incident

func inFlight(inc port.Incident) bool {
	switch inc.State {
	case StatePROpen, StateMerged, StateVerifying:
		return inc.Proposal != nil
	}
	return false
}

func (s *Server) targetLocks(ctx context.Context) (targetLocks, error) {
	incs, err := s.d.Store.ListByState(ctx, StatePROpen, StateMerged, StateVerifying)
	if err != nil {
		return nil, err
	}
	l := targetLocks{}
	for _, inc := range incs {
		l.add(inc)
	}
	return l, nil
}

func (l targetLocks) add(inc port.Incident) {
	if inFlight(inc) {
		t := inc.Proposal.Target
		l[objKey(t.Namespace, propose.TargetName(t))] = inc.ID
	}
}

// busy: the incident holding a lock on an object this incident's pending change(s) would edit ("" = free).
func (l targetLocks) busy(inc port.Incident) string {
	d := inc.Diagnosis
	if d == nil {
		return ""
	}
	var changes []contract.FixSpec
	if d.Fix != nil {
		changes = append(changes, *d.Fix)
	}
	if d.Mitigation != nil {
		changes = append(changes, d.Mitigation.Fix)
	}
	for _, c := range changes {
		t := propose.ChangedTarget(inc.Symptom, c)
		if other := l[objKey(t.Namespace, propose.TargetName(t))]; other != "" && other != inc.ID {
			return other
		}
	}
	return ""
}
