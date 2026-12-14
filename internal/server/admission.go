package server

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/MIERAI/remedy-platform/internal/admission"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// Continuous admission (design §6.18): a pass's diagnoses are not one batch. Workers pull from a root-first queue;
// while any diagnosis runs, the alerts are scanned again every Options.Rescan (default 20s), new incidents are opened
// and the queue is rebuilt — a root candidate that fires mid-pass goes ahead of every symptom incident that has not
// started yet and holds the ones of its namespace and window. Diagnoses in flight are never cancelled. New work is
// admitted for at most Options.PassMax (default 30m) after the diagnoses started; diagnoses still running then are
// cancelled (the incident stays diagnosing and is diagnosed again on the next pass) — a hard bound for `remedy once`.

const (
	defaultRescan  = 20 * time.Second
	defaultPassMax = 30 * time.Minute
)

// alertScan: what the latest intake saw.
type alertScan struct {
	active   map[string]bool // fingerprints currently reported by complete scanners
	complete bool            // every complete scanner answered
}

func (sc alertScan) scanned(s *Server) bool { return sc.complete && len(s.d.Scanners) > 0 }

func (sc alertScan) admission(s *Server) admission.Scan {
	return admission.Scan{Active: sc.active, Complete: sc.scanned(s)}
}

// intake: the webhook inbox and the scanners → new incidents (one per open fingerprint); resolved alerts end theirs.
func (s *Server) intake(ctx context.Context, r *Report, now time.Time) (alertScan, error) {
	s.mu.Lock()
	symptoms := s.in
	s.in = nil
	s.mu.Unlock()
	sc := alertScan{active: map[string]bool{}, complete: true}
	for _, scn := range s.d.Scanners {
		ss, err := s.scan(ctx, scn, now) // supervise.go
		if err != nil {
			r.fail(fmt.Errorf("scan %s: %w", scn.Name(), err))
			if scn.Complete() {
				sc.complete = false
			}
			continue
		}
		for _, sy := range ss {
			if scn.Complete() {
				sc.active[sy.Fingerprint] = true
			}
		}
		symptoms = append(symptoms, ss...)
	}
	r.Symptoms += len(symptoms)

	for _, sy := range symptoms {
		existing, err := s.d.Store.FindOpenByFingerprint(ctx, sy.Fingerprint)
		if err != nil {
			return sc, fmt.Errorf("store: %w", err)
		}
		if sy.EndsAt != nil { // Alertmanager says resolved
			if existing != nil {
				s.symptomGone(ctx, r, *existing, now, i18n.T("srv.alert-resolved"))
			}
			continue
		}
		if existing != nil {
			continue // one incident per fingerprint while it is open
		}
		if sy.Annotations[contract.AnnotationEvalAt] != "" { // handed in with its evaluation time (replay, manual): pinned
			sy.Annotations = withAnnotation(sy.Annotations, contract.AnnotationEvalPinned, "1")
		}
		inc := port.Incident{ID: incidentID(sy), Symptom: sy, State: StateOpen, CreatedAt: now, UpdatedAt: now}
		if err := s.d.Store.PutIncident(ctx, inc); err != nil {
			return sc, fmt.Errorf("store: %w", err)
		}
		r.Opened = append(r.Opened, inc.ID)
		r.touch(inc)
	}
	return sc, nil
}

// admit: the incidents to diagnose now, in the admission policy's order; skip = already started this pass. The policy
// decides (admission.Policy, internal/cascade by default); the loop writes what it decided.
func (s *Server) admit(ctx context.Context, r *Report, now time.Time, sc alertScan, skip map[string]bool) ([]port.Incident, error) {
	all, err := s.d.Store.ListByState(ctx, StateOpen, StateDiagnosing)
	if err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	todo := all[:0:0]
	for _, inc := range all {
		if !skip[inc.ID] {
			todo = append(todo, inc)
		}
	}
	ds, err := s.admissionPolicy().Admit(ctx, s.d.Store, admission.Input{Todo: todo, Scan: sc.admission(s), Now: now})
	if err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	var queue []port.Incident
	for _, d := range ds {
		inc := d.Incident
		switch d.Action {
		case admission.Diagnose:
			queue = append(queue, inc)
		case admission.Hold:
			if d.Changed {
				s.put(ctx, r, inc)
			}
			r.Held = append(r.Held, inc.ID+" → "+d.By)
		case admission.Close:
			if d.Outcome != "" {
				o := outcome(inc, d.Outcome, now, d.Note)
				inc.Outcome = &o
			}
			if s.put(ctx, r, inc) || d.Outcome == "" { // as before: a closed-unseen incident is listed even if its write failed
				r.Skipped = append(r.Skipped, inc.ID+": "+d.Note)
			}
		}
	}
	return queue, nil
}

// release: incidents the admission policy reopens (written back as it returned them).
func (s *Server) release(ctx context.Context, r *Report, now time.Time, sc alertScan) {
	incs, err := s.admissionPolicy().Release(ctx, s.d.Store, admission.Input{Scan: sc.admission(s), Now: now})
	if err != nil {
		r.fail(err)
		return
	}
	for _, inc := range incs {
		s.put(ctx, r, inc)
	}
}

func (s *Server) rescanEvery() time.Duration {
	if s.o.Rescan > 0 {
		return s.o.Rescan
	}
	return defaultRescan
}

func (s *Server) passMax() time.Duration {
	if s.o.PassMax > 0 {
		return s.o.PassMax
	}
	return defaultPassMax
}

// diagnosePhase: step 2 of a pass with continuous admission. Returns the latest scan.
func (s *Server) diagnosePhase(ctx context.Context, r *Report, now time.Time, sc alertScan) (alertScan, error) {
	var (
		mu       sync.Mutex // queue, started, inflight, sc, r
		cond     = sync.NewCond(&mu)
		started  = map[string]bool{}
		inflight int
		stopped  bool // no more admission (PassMax or ctx)
	)
	s.release(ctx, r, now, sc)
	queue, err := s.admit(ctx, r, now, sc, started)
	if err != nil {
		return sc, err
	}
	if len(queue) == 0 {
		return sc, nil
	}
	// pass_max is a hard bound (`remedy once` runs under a cap): no admission after it, and diagnoses still running
	// then are cancelled — the incident stays diagnosing and is diagnosed again on the next pass
	ctx, cancel := context.WithTimeout(ctx, s.passMax())
	defer cancel()
	done := make(chan struct{})
	var wg, rescans sync.WaitGroup
	// the re-scan: new incidents and a fresh root-first queue while anything runs
	rescans.Add(1)
	go func() {
		defer rescans.Done()
		tick := time.NewTicker(s.rescanEvery())
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				mu.Lock()
				stopped, queue = true, nil
				cond.Broadcast()
				mu.Unlock()
				return
			case <-tick.C:
			}
			var part Report
			at := s.d.Now().UTC()
			nsc, err := s.intake(ctx, &part, at)
			if err != nil {
				part.fail(err)
			}
			mu.Lock()
			skip := make(map[string]bool, len(started))
			for k := range started {
				skip[k] = true
			}
			mu.Unlock()
			q, err := s.admit(ctx, &part, at, nsc, skip)
			if err != nil {
				part.fail(err)
			}
			mu.Lock()
			if err == nil && !stopped {
				queue, sc = nil, nsc
				for _, inc := range q {
					if !started[inc.ID] {
						queue = append(queue, inc)
					}
				}
			}
			r.merge(part)
			cond.Broadcast()
			mu.Unlock()
		}
	}()
	for range s.workers() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				mu.Lock()
				for len(queue) == 0 && inflight > 0 {
					cond.Wait()
				}
				if len(queue) == 0 { // nothing queued and nothing running: the phase is over
					cond.Broadcast()
					mu.Unlock()
					return
				}
				inc := queue[0]
				queue = queue[1:]
				started[inc.ID] = true
				inflight++
				mu.Unlock()

				var part Report
				s.diagnose(ctx, &part, inc, s.d.Now().UTC())

				mu.Lock()
				inflight--
				r.merge(part)
				cond.Broadcast()
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	close(done)
	rescans.Wait() // a re-scan in progress finishes (its incidents are in the store) before the pass goes on
	// the leads are diagnosed now: their siblings (held while the lead had no diagnosis) are correlated in this pass
	if _, err := s.admit(ctx, r, s.d.Now().UTC(), sc, started); err != nil {
		r.fail(err)
	}
	r.Held = dedupe(r.Held)
	return sc, nil
}

func dedupe(ss []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, x := range ss {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	sort.Strings(out)
	return out
}

// newWork: between passes, is there an alert without an open incident (or a webhook delivery)? Read-only.
func (s *Server) newWork(ctx context.Context) bool {
	s.mu.Lock()
	inbox := len(s.in)
	s.mu.Unlock()
	if inbox > 0 {
		return true
	}
	for _, scn := range s.d.Scanners {
		ss, err := s.scan(ctx, scn, s.d.Now().UTC())
		if err != nil {
			continue
		}
		for _, sy := range ss {
			if sy.EndsAt != nil {
				continue
			}
			if inc, err := s.d.Store.FindOpenByFingerprint(ctx, sy.Fingerprint); err == nil && inc == nil {
				return true
			}
		}
	}
	return false
}
