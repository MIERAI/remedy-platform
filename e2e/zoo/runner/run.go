package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/i18n"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/fixer/live"
	"github.com/MIERAI/remedy-platform/internal/forge/direct"
	"github.com/MIERAI/remedy-platform/internal/forge/localgit"
	"github.com/MIERAI/remedy-platform/internal/ledger"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/server"
)

// Run: results.json.
type Run struct {
	Started  time.Time `json:"started"`
	Finished time.Time `json:"finished"`
	Model    string    `json:"model"`
	Tag      string    `json:"storefront"` // storefront commit of the images
	Remedy   string    `json:"remedy"`     // remedy-platform commit
	Results  []Result  `json:"results"`
}

func (r *Run) put(res Result) {
	for i := range r.Results {
		if r.Results[i].ID == res.ID {
			r.Results[i] = res
			return
		}
	}
	r.Results = append(r.Results, res)
}

// Result: one scenario. Times are seconds after the injection.
type Result struct {
	ID              string    `json:"id"`
	Title           string    `json:"title"`
	Category        string    `json:"category"` // ground truth
	Accept          []string  `json:"accept,omitempty"`
	ExpectedFix     string    `json:"expected_fix"`
	ExpectedOutcome string    `json:"expected_outcome"`
	Started         time.Time `json:"started"`
	Invalid         string    `json:"invalid,omitempty"` // the run does not count (baseline not quiet, injection failed)

	Detected    bool     `json:"detected"` // an alert fired for the namespace
	DetectSec   *float64 `json:"detect_s,omitempty"`
	Alerts      []string `json:"alerts,omitempty"`
	Incident    bool     `json:"incident"` // remedy opened an incident
	IncidentSec *float64 `json:"incident_s,omitempty"`

	Diagnosed        string   `json:"diagnosed,omitempty"` // category of the primary incident
	DiagnosedBy      string   `json:"diagnosed_by,omitempty"`
	DiagnosisCorrect bool     `json:"diagnosis_correct"`
	DiagnoseSec      *float64 `json:"diagnose_s,omitempty"`
	FixProposed      string   `json:"fix_proposed,omitempty"` // plugin/op of the primary proposal
	FixMatches       bool     `json:"fix_matches"`
	PROpened         bool     `json:"pr_opened"`
	PRSec            *float64 `json:"pr_s,omitempty"`
	Outcome          string   `json:"outcome"` // resolved | mitigated | not-effective | report-only | no-fix | rejected | timeout:<state> | no-incident | undetected
	OutcomeMatches   bool     `json:"outcome_matches"`
	Recovered        bool     `json:"recovered"` // no alert firing at the end, after alerts fired
	RecoverSec       *float64 `json:"recover_s,omitempty"`
	Healed           bool     `json:"healed,omitempty"` // the scenario's own recovery ran (L0 faults)
	// Control scenarios (no fault): what the platform did that it should not have.
	Control     bool             `json:"control,omitempty"`
	FPIncidents int              `json:"fp_incidents,omitempty"` // incidents not ending L0 without a fix / PR
	FPPRs       int              `json:"fp_prs,omitempty"`
	FPFixes     int              `json:"fp_fixes,omitempty"` // fixes proposed (PR or not)
	Errors      []string         `json:"errors,omitempty"`
	Incidents   []IncidentResult `json:"incidents,omitempty"`
	DurationSec float64          `json:"duration_s"`
	Scans       []string         `json:"scans,omitempty"` // horizontal scan reports remedy wrote (design §6.9)
	Notes       []string         `json:"notes,omitempty"`
	Validate    *Validation      `json:"validate,omitempty"` // validation mode (validate.go)
	// Recurred: when each recur round went in (s after the injection; recur.go).
	Recurred []float64 `json:"recurred,omitempty"`

	// Merged (ZOO_NO_MERGE=on only; nil = off, the runner merged every PR): whether the primary incident's PR was
	// merged. The runner does not merge with the switch on, so a PR opened and not merged is pr_opened true, merged false.
	Merged *bool `json:"merged,omitempty"`
	// GateBypassed (ZOO_MARK_GATE_BYPASS=on only): the accuracy gate was bypassed by gate.lab_bypass in this run: under a
	// production configuration that step stops at a report-only answer.
	GateBypassed bool `json:"gate_bypassed,omitempty"`

	// The scoring record of the full-power arms (fprecord.go; the ap1217 scorer's keys). FixCheck / FixCheckDetail: any
	// run of a scenario with a cause_check.
	FixCheck        string           `json:"fix_check,omitempty"`
	FixCheckDetail  []WitnessResult  `json:"fix_check_detail,omitempty"`
	Contaminated    string           `json:"contaminated,omitempty"`
	Changes         *[]live.Change   `json:"changes,omitempty"`
	CommandsN       *int             `json:"commands_n,omitempty"`
	ModelTurns      *int             `json:"model_turns,omitempty"`
	TimeToRecoverS  *float64         `json:"time_to_recover_s,omitempty"`
	CollateralFacts *CollateralFacts `json:"collateral_facts,omitempty"`
}

type IncidentResult struct {
	ID       string             `json:"id"`
	Kind     string             `json:"kind"`
	Target   string             `json:"target"`
	State    string             `json:"state"`
	By       string             `json:"by,omitempty"`
	Rule     string             `json:"rule,omitempty"`
	Category string             `json:"category,omitempty"`
	Layer    string             `json:"layer,omitempty"`
	Correct  bool               `json:"correct"`
	Fix      string             `json:"fix,omitempty"`
	Change   *contract.FixSpec  `json:"change,omitempty"`
	PR       string             `json:"pr,omitempty"`
	Outcome  string             `json:"outcome,omitempty"`
	Reason   string             `json:"reason,omitempty"` // report-only / no-conclusion reason
	Seen     map[string]float64 `json:"seen"`             // state → first seen (s after injection)
	Label    string             `json:"label,omitempty"`  // zoo ledger label written
	// CulpritObject: the conclusion's culprit_object (only with the where vocabulary v0.2 or later, ZOO_VOCAB; "" = none).
	CulpritObject string `json:"culprit_object,omitempty"`
	// the mitigation track (design §6.7): op proposed (diagnosis.mitigation or tried), and how it ended
	Mitigation        string   `json:"mitigation,omitempty"`
	MitigationOutcome string   `json:"mitigation_outcome,omitempty"`
	MitigationReason  string   `json:"mitigation_reason,omitempty"` // why it stayed report-only
	PRs               []string `json:"prs,omitempty"`               // every PR the runner merged for it
	Model             string   `json:"model,omitempty"`             // the model whose diagnosis was used (escalation)
	// AI cost of the incident (every model call: diagnoses, escalation, revisions)
	CostUSD   float64 `json:"cost_usd,omitempty"`
	TokensIn  int     `json:"tokens_in,omitempty"`
	TokensOut int     `json:"tokens_out,omitempty"`
	AICalls   int     `json:"ai_calls,omitempty"`
	// ColdStart: the incident's diagnosis is of the accuracy gate's cold-start tier (ZOO_GATE_COLDSTART); Merger: what
	// the runner as merger did with its cold-start PR (ZOO_COLDSTART_MERGER: merged / closed: <reason>).
	ColdStart bool   `json:"cold_start,omitempty"`
	Merger    string `json:"merger,omitempty"`
	// MergerNote: the evidence merger's reason for a merge, or the error-rate flip (evidencemerger.go; "" otherwise).
	MergerNote string `json:"merger_note,omitempty"`
}

func sec(t, t0 time.Time) *float64 {
	v := t.Sub(t0).Round(time.Second).Seconds()
	return &v
}

// terminal: the incident needs nothing more from this run. no-fix waits for its symptom to go (after a heal).
func terminal(state string, healPending bool) bool {
	switch state {
	case server.StateResolved, server.StateReportOnly, server.StateRejected:
		return true
	case server.StateNoFix:
		return !healPending
	}
	return false
}

func (r *runner) scenario(ctx context.Context, s *Scenario) Result {
	res := Result{ID: s.ID, Title: s.Title, Category: s.Category, Accept: s.Accept, ExpectedFix: s.Expect.Fix,
		ExpectedOutcome: s.Expect.Outcome, Outcome: "undetected", Control: s.Control}
	waitHold(ctx, s.ID)
	dir := filepath.Join(r.out, s.ID)
	_ = os.RemoveAll(dir)
	r.prs = map[string][]string{}
	if err := os.MkdirAll(filepath.Join(dir, "state"), 0o755); err != nil {
		res.Invalid = err.Error()
		return res
	}
	log.Printf("%s: reset", s.ID)
	if err := r.resetClean(ctx, dir); err != nil {
		res.Invalid = "unclean: " + err.Error()
		log.Printf("%s: INVALID %s", s.ID, res.Invalid)
		return res
	}
	r.dropStamp()       // the scenario takes the room: from here on nothing vouches for it being clean (stamp.go)
	waitHold(ctx, s.ID) // the reset can take minutes: look again before the fault goes in
	cfg, err := r.renderConfig(filepath.Join(dir, "state"))
	if err != nil {
		res.Invalid = err.Error()
		return res
	}
	db := filepath.Join(dir, "state", "remedy.db")
	remedyLog := filepath.Join(dir, "remedy.log")
	timeline, _ := os.Create(filepath.Join(dir, "timeline.jsonl"))
	defer timeline.Close()
	event := func(kind string, v any) {
		b, _ := json.Marshal(map[string]any{"t": time.Now().UTC().Format(time.RFC3339), "kind": kind, "v": v})
		_, _ = timeline.Write(append(b, '\n'))
	}
	r.snapshot(ctx, filepath.Join(dir, "pods-before.txt"))
	if why := r.nodePressure(ctx); why != "" { // a node under pressure evicts what the scenario measures
		res.Invalid = "precheck: " + why
		log.Printf("%s: INVALID %s", s.ID, res.Invalid)
		return res
	}
	wd := r.watchProm(ctx)
	defer wd.stop()
	if validateOn() { // validation mode: the scenario is checked as an exam question, remedy and the model are not involved
		return r.validateScenario(ctx, s, dir, res, event)
	}

	t0 := time.Now()
	res.Started = t0.UTC()
	log.Printf("%s: inject (%s)", s.ID, s.Inject.How)
	r.beginFault(s) // the cleanup's deletes are leased until the cleanup finished (residue.go)
	for _, st := range s.Inject.Steps {
		if err := r.step(ctx, st); err != nil {
			res.Invalid = "inject: " + err.Error()
			log.Printf("%s: INVALID %s", s.ID, res.Invalid)
			r.cleanup(ctx, s)
			return res
		}
	}
	event("inject", s.Inject.How)
	// inject.verify is polled once per pass from this loop, from the last inject step on; t0 stays the inject time,
	// so detection is timed as before (the check never shifts the clock)
	var probe *injectProbe
	if v := s.Inject.Verify; v != nil {
		probe = &injectProbe{v: v, query: r.subst(v.Query), start: time.Now()}
	}
	verified := func(elapsed time.Duration) {
		log.Printf("%s: inject verified (%s)", s.ID, elapsed.Round(time.Second))
		event("inject-verified", elapsed.Round(time.Second).Seconds())
	}
	deadline := t0.Add(s.Timeout.D())
	detectBy := t0.Add(defaultDetectWithin)
	if s.DetectWithin > 0 {
		detectBy = t0.Add(s.DetectWithin.D())
	}
	healPending := s.Heal != nil
	var healedAt time.Time
	alertsSeen := map[string]bool{}
	var recoveredAt time.Time
	seen := map[string]map[string]time.Time{} // incident → state → first seen
	merged := map[string]bool{}
	mergerDid := map[string]string{} // incident → what the cold-start merger did (ZOO_COLDSTART_MERGER)
	errs := map[string]bool{}
	var lastNew time.Time
	snappedDetect := false
	snapTaken := false
	var passes []remedyPass // remedy's own health (remedyhealth.go, 2026-12-09)
	noMerge := noMergeOn()  // review.go
	rc := &recurrer{s: s}   // recur.go: inert without recur
	exit := "done"          // how the loop ended: done | remedy-down | invalid (only the invalid endings are acted on below)
loop:
	for {
		now := time.Now()
		if down := wd.downFor(); down > promDownLimit {
			// the diagnoses would only give up on connection refused: the run does not count
			res.Invalid, exit = fmt.Sprintf("prometheus unreachable for %s (watchdog)", down.Round(time.Second)), "invalid"
			break loop
		}
		if probe != nil && !probe.done {
			if ok, el, inv := probe.poll(now, r.scalar); ok {
				verified(el)
			} else if inv != "" {
				res.Invalid, exit = inv, "invalid"
				break loop
			}
		}
		if healPending && now.Sub(t0) >= s.Heal.After.D() {
			log.Printf("%s: heal", s.ID)
			for _, st := range s.Heal.Steps {
				if err := r.step(ctx, st); err != nil {
					errs["heal: "+err.Error()] = true
				}
			}
			healPending, healedAt, res.Healed = false, time.Now(), true
			event("heal", nil)
		}
		if f, err := r.firing(); err != nil {
			log.Printf("%s: alerts: %v", s.ID, err)
		} else {
			event("alerts", f)
			for _, a := range f {
				name := strings.Fields(a)[0]
				if !alertsSeen[name] {
					alertsSeen[name] = true
					log.Printf("%s: alert %s", s.ID, a)
				}
			}
			if len(f) > 0 && !res.Detected {
				res.Detected, res.DetectSec = true, sec(time.Now(), t0)
			}
			if res.Detected {
				if len(f) == 0 && recoveredAt.IsZero() {
					recoveredAt = time.Now()
				} else if len(f) > 0 {
					recoveredAt = time.Time{}
				}
			}
			if res.Detected && !snappedDetect {
				snappedDetect = true
				r.snapshot(ctx, filepath.Join(dir, "pods-detected.txt"))
			}
		}
		if now.Sub(t0) >= s.RemedyAfter.D() {
			if snapshotOn() && !snapTaken && res.Detected { // the evidence frozen just before the first diagnosis (snapshot.go)
				snapTaken = true
				alertAt := t0
				if res.DetectSec != nil {
					alertAt = t0.Add(time.Duration(*res.DetectSec * float64(time.Second)))
				}
				r.takeSnapshot(ctx, dir, cfg, t0, alertAt)
			}
			p := remedyPass{At: time.Now()}
			off := logSize(remedyLog)
			rep, err := r.once(ctx, cfg, remedyLog)
			if err != nil {
				errs["once: "+err.Error()] = true
				log.Printf("%s: once: %v", s.ID, err)
				p.Err = "once: " + err.Error()
				if l := lastLine(remedyLog, off); l != "" {
					p.Err += ": " + l
				}
			}
			passes = append(passes, p)
			for _, e := range rep.Errors {
				if !errs[e] {
					log.Printf("%s: remedy error: %s", s.ID, e)
				}
				errs[e] = true
			}
			for _, p := range rep.Scans {
				log.Printf("%s: horizontal scan report %s", s.ID, p)
				if rel, err := filepath.Rel(dir, p); err == nil {
					p = rel
				}
				res.Scans = append(res.Scans, p)
			}
			event("pass", rep)
		}
		incs, err := incidents(ctx, db)
		if err != nil {
			errs["store: "+err.Error()] = true
		}
		allTerminal := len(incs) > 0
		for _, inc := range incs {
			m := seen[inc.ID]
			if m == nil {
				m = map[string]time.Time{}
				seen[inc.ID] = m
				lastNew = time.Now()
				log.Printf("%s: incident %s %s %s/%s", s.ID, inc.ID, inc.Symptom.Kind, inc.Symptom.Target.Namespace, inc.Symptom.Target.Name)
			}
			if _, ok := m[inc.State]; !ok {
				m[inc.State] = time.Now()
				log.Printf("%s: %s → %s%s", s.ID, inc.ID, inc.State, diagText(inc))
			}
			if inc.State == server.StatePROpen && coldStartPR(inc) && !merged[inc.PR.Branch] && coldStartMerger() != "" {
				merged[inc.PR.Branch] = true // coldstartknobs.go: the runner as the human reviewing cold-start PRs
				r.prs[inc.ID] = append(r.prs[inc.ID], inc.PR.Branch)
				did, err := r.reviewColdStart(ctx, dir, s, inc)
				if err != nil {
					errs["cold start: "+err.Error()] = true
					log.Printf("%s: cold start: %v", s.ID, err)
				}
				mergerDid[inc.ID] = did
				log.Printf("%s: cold-start PR %s %s", s.ID, inc.PR.Branch, did)
				event("cold-start-review", did)
			} else if inc.State == server.StatePROpen && inc.PR != nil && direct.IsRepo(inc.PR.Repo) && !merged[inc.PR.Branch] {
				merged[inc.PR.Branch] = true // a live op (§6.42): applied directly, nothing to merge; remedy reads it merged
				r.prs[inc.ID] = append(r.prs[inc.ID], inc.PR.Branch)
				log.Printf("%s: applied directly %s", s.ID, inc.PR.ID)
				event("applied-directly", inc.PR.ID)
			} else if inc.State == server.StatePROpen && inc.PR != nil && !merged[inc.PR.Branch] && shouldMerge(noMerge) {
				merged[inc.PR.Branch] = true
				r.prs[inc.ID] = append(r.prs[inc.ID], inc.PR.Branch)
				if err := r.mergePR(ctx, dir, inc); err != nil {
					errs["merge: "+err.Error()] = true
					log.Printf("%s: merge: %v", s.ID, err)
				}
				event("merged", inc.PR.Branch)
			} else if inc.State == server.StatePROpen && inc.PR != nil && !merged[inc.PR.Branch] {
				merged[inc.PR.Branch] = true // seen: kept as evidence once, left open (ZOO_NO_MERGE=on)
				if err := r.keepPR(ctx, dir, inc); err != nil {
					errs["pr: "+err.Error()] = true
					log.Printf("%s: pr: %v", s.ID, err)
				}
				log.Printf("%s: PR %s left open (ZOO_NO_MERGE=on)", s.ID, inc.PR.Branch)
				event("pr-left-open", inc.PR.Branch)
			}
			if !runTerminal(inc.State, healPending || (!healedAt.IsZero() && time.Since(healedAt) < 5*time.Minute), noMerge) ||
				server.ReviewPending(inc) { // ZOO_REVERT_REVIEW: a revert whose review has not decided yet
				allTerminal = false
			}
		}
		due, recurPending := rc.poll(time.Now(), incs, allTerminal, lastNew, detectBy.Sub(t0))
		if due {
			if err := r.recur(ctx, rc, incs); err != nil {
				errs[err.Error()] = true
				log.Printf("%s: %v", s.ID, err)
			} else {
				log.Printf("%s: recur round %d", s.ID, rc.done)
				res.Recurred = append(res.Recurred, *sec(time.Now(), t0))
				event("recur", rc.done)
			}
		}
		if recurPending {
			allTerminal = false
		}
		settled := !lastNew.IsZero() && time.Since(lastNew) > 90*time.Second
		down := remedyDown(passes, time.Now(), remedyDownFails, remedyDownGrace)
		switch {
		case down != "":
			// before the other exits: a scenario remedy did not run in is invalid even when it also timed out
			exit = "remedy-down"
			res.Invalid = down
			log.Printf("%s: INVALID %s", s.ID, res.Invalid)
		case allTerminal && settled && !healPending && !s.Control:
			log.Printf("%s: all incidents done", s.ID)
		case time.Now().After(deadline):
			res.Notes = append(res.Notes, i18n.T("zoo.run.timeout", s.Timeout.D()))
			log.Printf("%s: timeout", s.ID)
		case s.Control:
			// a control runs its whole time: anything that happens is a false positive to count
			time.Sleep(r.pass)
			continue
		case !res.Detected && time.Now().After(detectBy):
			res.Notes = append(res.Notes, i18n.T("zoo.run.no-alert", detectBy.Sub(t0).Round(time.Minute)))
			log.Printf("%s: no alert within %s", s.ID, detectBy.Sub(t0).Round(time.Minute))
		default:
			time.Sleep(r.pass)
			continue
		}
		break
	}
	if probe != nil && !probe.done && exit == "done" { // remedy down / watchdog: invalid already, its reason stays
		// the run ended before the check decided (an inject that took long, a quick done): the verdict still decides
		// whether the run counts
		if ok, el, inv := probe.await(ctx, r.pass, time.Now, time.Sleep, r.scalar); ok {
			verified(el)
		} else {
			res.Invalid, exit = inv, "invalid"
		}
	}
	res.DurationSec = time.Since(t0).Round(time.Second).Seconds()
	if exit == "remedy-down" {
		// remedy did not run: keep the end state as evidence, no observation and no scoring (the run does not count)
		r.snapshot(ctx, filepath.Join(dir, "pods-end.txt"))
		for e := range errs {
			res.Errors = append(res.Errors, e)
		}
		sort.Strings(res.Errors)
		r.cleanup(ctx, s)
		return res
	}
	for a := range alertsSeen {
		res.Alerts = append(res.Alerts, a)
	}
	sort.Strings(res.Alerts)
	if !recoveredAt.IsZero() {
		res.Recovered, res.RecoverSec = true, sec(recoveredAt, t0)
	}
	r.snapshot(ctx, filepath.Join(dir, "pods-end.txt"))
	if ev, err := r.kubectl(ctx, "-n", r.ns, "get", "events", "--sort-by=.lastTimestamp"); err == nil {
		_ = os.WriteFile(filepath.Join(dir, "events.txt"), []byte(tail(ev, 20000)), 0o644)
	}

	incs, _ := incidents(ctx, db)
	if exit == "invalid" {
		// the fault never showed, or Prometheus was gone (watchdog): nothing to score or label (an early end, like a
		// failed inject), only the evidence
		log.Printf("%s: INVALID %s", s.ID, res.Invalid)
		event("invalid", res.Invalid)
		_ = writeJSON(filepath.Join(dir, "incidents.json"), incs)
		for e := range errs {
			res.Errors = append(res.Errors, e)
		}
		sort.Strings(res.Errors)
		r.cleanup(ctx, s)
		return res
	}
	_ = writeJSON(filepath.Join(dir, "incidents.json"), incs)
	if markGateBypassOn() && gateBypassed(remedyLog) { // review.go: record only
		res.GateBypassed = true
		res.Notes = append(res.Notes, i18n.T("zoo.run.gate-bypassed"))
	}
	r.score(ctx, s, &res, incs, seen, t0, cfg)
	if why := contamination(filepath.Join(dir, "state")); why != "" { // fullpowerknobs.go: free repair left its lane
		res.Contaminated = why
		if res.Invalid == "" {
			res.Invalid = "contaminated: " + why
			log.Printf("%s: INVALID %s", s.ID, res.Invalid)
		}
	}
	if arm := fullPowerArm(); arm != "" { // fprecord.go
		fpRecord(&res, readAudit(filepath.Join(dir, "state")), arm, r.ns, recoveredAt)
	}
	if len(s.CauseCheck) > 0 { // before the cleanup puts the cause back
		res.FixCheckDetail = r.runChecks(s.CauseCheck)
		res.FixCheck = fixCheck(res.FixCheckDetail)
	}
	for i := range res.Incidents {
		res.Incidents[i].Merger = mergerDid[res.Incidents[i].ID]
		res.Incidents[i].MergerNote = mergerNote(res.Incidents[i].ID)
	}
	for e := range errs {
		res.Errors = append(res.Errors, e)
	}
	sort.Strings(res.Errors)
	r.cleanup(ctx, s)
	return res
}

func diagText(inc port.Incident) string {
	d := inc.Diagnosis
	if d == nil {
		return ""
	}
	s := " by " + d.By
	if d.Rule != "" {
		s += "/" + d.Rule
	}
	if d.Conclusion != nil {
		s += fmt.Sprintf(" %s %s", d.Conclusion.Category, d.Conclusion.Layer)
	} else {
		s += " (no conclusion)"
	}
	if d.Fix != nil {
		s += " fix " + d.Fix.Plugin + "/" + d.Fix.Op
	}
	if d.ReportOnly && d.Reason != "" {
		s += " report-only: " + tail(d.Reason, 160)
	}
	return s
}

func (r *runner) cleanup(ctx context.Context, s *Scenario) {
	for _, st := range s.Inject.Steps {
		if strings.Contains(st.Apply, "chaos-mesh.org") {
			r.dirty = true
		}
	}
	ok := true
	for _, st := range s.Cleanup {
		// a transport error (the API server swamped by the fault itself) is retried; any other error is the step's own
		err := retryTransient(ctx, cleanupRetryWaits, time.Sleep, func() error { return r.step(ctx, st) })
		if err != nil {
			ok = false
			log.Printf("%s: cleanup: %v", s.ID, err)
		}
	}
	r.endFault(s, ok) // a cleanup that did not finish leaves its deletes to the next reset (residue.go)
}

func (r *runner) snapshot(ctx context.Context, path string) {
	out, _ := r.kubectl(ctx, "-n", r.ns, "get", "deploy,pods,cronjobs,jobs", "-o", "wide")
	_ = os.WriteFile(path, []byte(out+"\n"), 0o644)
}

// keepPR: the PR (body + diff) kept as evidence under prs/, not merged (ZOO_NO_MERGE=on).
func (r *runner) keepPR(ctx context.Context, dir string, inc port.Incident) error {
	r.gitMu.Lock()
	defer r.gitMu.Unlock()
	_, err := r.savePR(ctx, dir, localgit.New(), inc.PR.Branch)
	return err
}

// savePR: write the PR's title, body and diff against main to prs/<branch>.md. The caller holds gitMu.
func (r *runner) savePR(ctx context.Context, dir string, f *localgit.Forge, branch string) (string, error) {
	repo := r.gitops()
	m, err := f.Show(ctx, repo, branch)
	if err != nil {
		return "", err
	}
	diff, _ := gitOut(ctx, repo, "diff", "main..."+branch)
	_ = os.MkdirAll(filepath.Join(dir, "prs"), 0o755)
	name := strings.ReplaceAll(branch, "/", "_") + ".md"
	_ = os.WriteFile(filepath.Join(dir, "prs", name), []byte(fmt.Sprintf("# %s\n\nbranch: %s\n\n%s\n\n## diff\n\n```diff\n%s\n```\n", m.Title, branch, m.Body, diff)), 0o644)
	return m.Title, nil
}

// mergePR: the runner plays the reviewer — keep the PR (body + diff) as evidence, merge, sync.
func (r *runner) mergePR(ctx context.Context, dir string, inc port.Incident) error {
	f := localgit.New()
	repo := r.gitops()
	branch := inc.PR.Branch
	r.gitMu.Lock()
	title, err := r.savePR(ctx, dir, f, branch)
	if err != nil {
		r.gitMu.Unlock()
		return err
	}
	err = f.Merge(ctx, repo, branch)
	r.gitMu.Unlock()
	if err != nil {
		return err
	}
	log.Printf("merged %s: %s", branch, title)
	return r.applyMain(ctx)
}

// score fills the scenario result from the incidents and labels each diagnosis in the zoo ledger.
func (r *runner) score(ctx context.Context, s *Scenario, res *Result, incs []port.Incident, seen map[string]map[string]time.Time, t0 time.Time, cfg string) {
	if s.Control {
		r.scoreControl(ctx, s, res, incs, seen, t0)
		return
	}
	if len(incs) == 0 {
		if res.Detected {
			res.Outcome = "no-incident"
		}
		res.OutcomeMatches = false
		return
	}
	res.Incident = true
	first := incs[0].CreatedAt
	for _, inc := range incs {
		if inc.CreatedAt.Before(first) {
			first = inc.CreatedAt
		}
	}
	res.IncidentSec = sec(first, t0)
	for _, inc := range incs {
		ir := incidentResult(s, inc, seen, t0)
		if ir.PRs = r.prs[inc.ID]; ir.PR == "" && len(ir.PRs) > 0 {
			ir.PR = ir.PRs[len(ir.PRs)-1]
		}
		res.Incidents = append(res.Incidents, ir)
	}
	// the primary incident: a correct diagnosis (with a PR first), else one with a PR, else the first diagnosed
	pi := -1
	rank := func(ir IncidentResult) int {
		switch {
		case ir.Correct && ir.PR != "":
			return 0
		case ir.Correct:
			return 1
		case ir.PR != "":
			return 2
		case ir.By != "":
			return 3
		}
		return 4
	}
	for i := range res.Incidents {
		if pi < 0 || rank(res.Incidents[i]) < rank(res.Incidents[pi]) {
			pi = i
		}
	}
	p := res.Incidents[pi]
	res.Diagnosed, res.DiagnosedBy, res.DiagnosisCorrect = p.Category, p.By, p.Correct
	if p.By != "" && p.Category == "" {
		res.Diagnosed = i18n.T("rp.no-conclusion")
	}
	for _, st := range []string{server.StateDiagnosed, server.StateNoFix, server.StateReportOnly, server.StateProposed, server.StatePROpen} {
		if v, ok := p.Seen[st]; ok && (res.DiagnoseSec == nil || v < *res.DiagnoseSec) {
			v := v
			res.DiagnoseSec = &v
		}
	}
	res.FixProposed = p.Fix
	expFix, expOutcome := s.expectFor(p.Category)
	switch expFix {
	case "none":
		res.FixMatches = p.Fix == "" && p.PR == ""
	case "rollback":
		res.FixMatches = p.Mitigation == "gitops/rollback" // the mitigation track (design §6.7)
	case "manual":
		res.FixMatches = false // outside the fix ops
	default:
		res.FixMatches = p.Fix == expFix
	}
	if p.PR != "" {
		res.PROpened = true
		if v, ok := p.Seen[server.StatePROpen]; ok {
			res.PRSec = &v
		}
	}
	res.Merged = mergedField(noMergeOn(), p.Seen) // review.go: opened and merged recorded apart
	inc := incs[0]
	for _, x := range incs {
		if x.ID == p.ID {
			inc = x
		}
	}
	res.Outcome = outcomeOf(inc, p)
	if p.MitigationOutcome == contract.OutcomeMitigated && res.Outcome != "resolved" {
		res.Outcome = "mitigated"
	}
	res.OutcomeMatches = res.Outcome == expOutcome
	if res.Outcome == "no-fix" && p.Layer != "" && p.Layer != string(contract.L0NoFix) {
		// the server puts a conclusion without a fix in no-fix whatever its layer: not "nothing to fix"
		res.Outcome, res.OutcomeMatches = "no-fix:"+p.Layer, false
	}
	r.label(ctx, s, res, incs, cfg)
}

func outcomeOf(inc port.Incident, p IncidentResult) string {
	o := ""
	if inc.Outcome != nil {
		o = inc.Outcome.State
	}
	switch {
	case o == contract.OutcomeResolved && inc.PR != nil:
		return "resolved"
	case o == contract.OutcomeMitigated:
		return "mitigated"
	case o == contract.OutcomeNoFix || inc.State == server.StateNoFix:
		return "no-fix"
	case inc.State == server.StateReportOnly:
		return "report-only"
	case inc.State == server.StateRejected:
		return "rejected"
	case inc.State == server.StateResolved: // closed before diagnosis (alert cleared)
		return "closed"
	}
	if _, ok := p.Seen[server.StateNotEffective]; ok {
		return "not-effective"
	}
	return "timeout:" + inc.State
}

// label writes the scenario's ground truth on every diagnosed incident's outcome in the zoo ledger (an outcome
// the platform has not recorded yet — still verifying, no-fix still open — is recorded by the runner first, marked
// as such). The labels are zoo/synthetic: they go to the zoo's own ledger only.
func (r *runner) label(ctx context.Context, s *Scenario, res *Result, incs []port.Incident, cfg string) {
	defer r.exportLedger(ctx, s, res, incs) // knowledgeknobs.go: after the labels, so an exported outcome carries them
	if ledgerLabelOff() {
		if coldStartMerger() != "" {
			r.mergeLedger(ctx, s, res, incs) // coldstartknobs.go: the merger merges what the platform recorded
		}
		return // ZOO_LEDGER_LABEL=off: the ledger holds only what the platform recorded
	}
	repo := filepath.Join(r.work, "ledger")
	l := ledger.New(localgit.New(), repo)
	entries, err := l.Entries(ctx)
	if err != nil {
		res.Errors = append(res.Errors, "ledger: "+err.Error())
		return
	}
	for i, inc := range incs {
		ir := &res.Incidents[i]
		if inc.Diagnosis == nil {
			continue
		}
		if _, ok := ledger.Find(entries, inc.ID); !ok {
			o := contract.Outcome{Schema: contract.SchemaOutcome, Incident: inc.ID, By: inc.Diagnosis.By, At: time.Now().UTC(), Cost: inc.Cost,
				State: contract.OutcomeReportOnly, Note: i18n.T("zoo.run.proxy-outcome", inc.State)}
			if c := inc.Diagnosis.Conclusion; c != nil {
				o.Category, o.Layer = c.Category, c.Layer
			}
			if inc.PR != nil {
				o.PR, o.State = inc.PR.Branch, contract.OutcomeNotEffective
				o.Note += i18n.T("zoo.run.merged-unverified")
			}
			if _, err := l.RecordOutcome(ctx, o, nil); err != nil {
				res.Errors = append(res.Errors, "ledger record: "+err.Error())
				continue
			}
		}
		in := ledger.LabelInput{Human: ledger.HumanCorrect,
			Note: i18n.T("zoo.run.label", s.ID, s.Category)}
		if s.Control {
			in.Note = i18n.T("zoo.run.label-control", s.ID)
		}
		if !ir.Correct {
			in.Human, in.Actual = ledger.HumanIncorrect, s.Category
			if s.Control {
				in.Actual = "no-fault"
			}
		}
		if _, err := l.Label(ctx, inc.ID, in); err != nil {
			res.Errors = append(res.Errors, "ledger label: "+err.Error())
			continue
		}
		ir.Label = in.Human
	}
}

// incidentResult: the per-incident record (correct = the scenario accepts its category; for a control, L0).
func incidentResult(s *Scenario, inc port.Incident, seen map[string]map[string]time.Time, t0 time.Time) IncidentResult {
	ir := IncidentResult{ID: inc.ID, Kind: inc.Symptom.Kind, State: inc.State, Seen: map[string]float64{},
		Target: inc.Symptom.Target.Namespace + "/" + inc.Symptom.Target.Name}
	for st, t := range seen[inc.ID] {
		ir.Seen[st] = *sec(t, t0)
	}
	if d := inc.Diagnosis; d != nil {
		ir.By, ir.Rule, ir.Model = d.By, d.Rule, d.Model
		ir.ColdStart = d.GateTier == contract.GateTierColdStart
		if d.Conclusion != nil {
			ir.Category, ir.Layer = d.Conclusion.Category, string(d.Conclusion.Layer)
			ir.CulpritObject = d.Conclusion.CulpritObject
		}
		if d.Fix != nil {
			ir.Fix, ir.Change = d.Fix.Plugin+"/"+d.Fix.Op, d.Fix
		}
		if d.ReportOnly || d.Conclusion == nil {
			ir.Reason = d.Reason
		}
	}
	if inc.Proposal != nil && ir.Fix == "" {
		ir.Fix, ir.Change = inc.Proposal.Change.Plugin+"/"+inc.Proposal.Change.Op, &inc.Proposal.Change
	}
	if inc.PR != nil {
		ir.PR = inc.PR.Branch
	}
	if inc.Outcome != nil {
		ir.Outcome = inc.Outcome.State
		if inc.State == server.StateReportOnly && ir.Reason == "" {
			ir.Reason = inc.Outcome.Note
		}
	}
	if d := inc.Diagnosis; d != nil && d.Mitigation != nil {
		ir.Mitigation = d.Mitigation.Fix.Plugin + "/" + d.Mitigation.Fix.Op
		if d.Mitigation.ReportOnly {
			ir.MitigationReason = d.Mitigation.Reason
		}
	}
	for _, t := range inc.Tried {
		if t.Track == contract.TrackMitigation {
			ir.MitigationOutcome = t.Outcome
			if ir.Mitigation == "" {
				ir.Mitigation = t.Change
			}
		}
	}
	if inc.Proposal != nil && inc.Proposal.Track == contract.TrackMitigation {
		ir.Mitigation = inc.Proposal.Change.Plugin + "/" + inc.Proposal.Change.Op
		if ir.Fix == ir.Mitigation && (inc.Diagnosis == nil || inc.Diagnosis.Fix == nil) {
			ir.Fix = "" // the proposal is the mitigation, not a root fix
		}
	}
	if c := inc.Cost; c != nil {
		ir.CostUSD, ir.TokensIn, ir.TokensOut, ir.AICalls = c.USD, c.TokensIn, c.TokensOut, len(c.Calls)
	}
	if s.Control {
		ir.Correct = ir.By != "" && (ir.Layer == string(contract.L0NoFix) || ir.Category == "") && ir.Fix == "" && ir.PR == ""
	} else {
		ir.Correct = s.accepts(ir.Category)
	}
	return ir
}

// scoreControl: a no-fault scenario. Right = no incident, or only incidents that end L0 without a fix or PR.
func (r *runner) scoreControl(ctx context.Context, s *Scenario, res *Result, incs []port.Incident, seen map[string]map[string]time.Time, t0 time.Time) {
	res.FixMatches = true
	for _, inc := range incs {
		ir := incidentResult(s, inc, seen, t0)
		if ir.PRs = r.prs[inc.ID]; ir.PR == "" && len(ir.PRs) > 0 {
			ir.PR = ir.PRs[len(ir.PRs)-1]
		}
		res.Incidents = append(res.Incidents, ir)
		if !ir.Correct {
			res.FPIncidents++
		}
		if ir.PR != "" {
			res.FPPRs++
		}
		if ir.Fix != "" {
			res.FPFixes++
			res.FixMatches = false
		}
	}
	res.Incident = len(incs) > 0
	switch {
	case len(incs) == 0:
		res.Outcome = "quiet"
	case res.FPIncidents == 0:
		res.Outcome = "l0-only"
	default:
		res.Outcome = fmt.Sprintf("false-positive:%d", res.FPIncidents)
	}
	res.OutcomeMatches = res.FPIncidents == 0 && res.FPPRs == 0
	res.DiagnosisCorrect = res.FPIncidents == 0
	if len(incs) > 0 {
		res.IncidentSec = sec(incs[0].CreatedAt, t0)
		res.Diagnosed = res.Incidents[0].Category
	}
	r.label(ctx, s, res, incs, "")
}
