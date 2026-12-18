package main

// Replay (README「回放」): re-run only what happens after an alert — context → diagnosis (rules + AI) → proposal →
// gate / fixer-plugin checks → the incident's final state — from fixtures (fixture.go), without the cluster.
//
// Per incident and repeat: a fresh state dir, a fresh git repo holding the fixture's gitops tree (forge localgit:
// "opening a PR" is a branch there), a fresh zoo ledger, and a small HTTP proxy in front of the Prometheus that
// serves the fixture: a local Prometheus on a copy of the zoo's TSDB (docker), with queries that carry no time
// pinned to the moment the live pass diagnosed (rules), or — without a TSDB — only the recorded results. Then
// `remedy once --symptom` like the live runner, plus up to two more passes while the incident is still moving.
//
// What replay cannot measure: whether the fix works (nothing is merged or deployed — "PR" is the best outcome),
// what happens after a merge (verify, re-diagnosis), alert timing and dedupe across incidents.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/intake"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/regress"
	"github.com/MIERAI/remedy-platform/internal/server"
)

const promImage = "quay.io/prometheus/prometheus:v3.16.0-distroless" // the zoo's Prometheus version

type replayer struct {
	zoo, repo, out, replayDir, bin string
	config, model                  string // remedy config template (default <zoo>/remedy.zoo.yaml); @MODEL@
	language                       string // @LANG@
	n, jobs                        int
	label                          string
	catalog                        []*Scenario
	deadline                       time.Time // no replay job starts after it (zero = none)

	// snaps: scenario id → its frozen evidence (snapshot.go; <fixtures>/<id>.snapshot). With one, the replayed remedy's logs /
	// kube_objects / external_actors / db_observe answer from it (fake kubectl / psql); without, those sections are dropped.
	snaps map[string]string

	mu     sync.Mutex
	proms  map[string]string // tsdb id → base URL
	mapper *intake.Mapper    // the config's alert intake: alerts it ignores are not replayed
}

// loadMapper: intake.alerts of the config template (nil when it has none).
func (rp *replayer) loadMapper() error {
	tpl := rp.config
	if tpl == "" {
		tpl = filepath.Join(rp.zoo, "remedy.zoo.yaml")
	}
	b, err := os.ReadFile(tpl)
	if err != nil {
		return err
	}
	var c struct {
		Intake struct {
			Alerts *intake.MappingConfig `yaml:"alerts"`
		} `yaml:"intake"`
	}
	if err := yaml.Unmarshal(b, &c); err != nil {
		return err
	}
	if c.Intake.Alerts == nil {
		return nil
	}
	rp.mapper, err = intake.NewMapper(*c.Intake.Alerts)
	return err
}

// ReplayReport: replay.json.
type ReplayReport struct {
	Label    string           `json:"label"`
	Started  time.Time        `json:"started"`
	Finished time.Time        `json:"finished"`
	Remedy   string           `json:"remedy"`
	Model    string           `json:"model"`
	N        int              `json:"n"`
	Fixtures string           `json:"fixtures"`
	Results  []ReplayScenario `json:"results"`
	// Pending: regression fixtures without a trustworthy label: not replayed, not scored.
	Pending []string `json:"pending,omitempty"`
}

type ReplayScenario struct {
	// SnapshotID / EvidenceMode: which frozen evidence the replay used and how (design 13.3): SNAPSHOT_REPLAY_FIXED (the
	// model queries the snapshot; free SQL is not supported) or "" (no snapshot: the live-cluster sources were dropped).
	SnapshotID      string      `json:"snapshot_id,omitempty"`
	EvidenceMode    string      `json:"evidence_mode,omitempty"`
	ID              string      `json:"id"`
	Scenario        string      `json:"scenario,omitempty"`     // the zoo scenario (regression fixtures: may be "")
	Regression      bool        `json:"regression,omitempty"`   // a regression fixture (its own expectation)
	LabelSource     string      `json:"label_source,omitempty"` // zoo-scenario | human | verified-resolved
	Category        string      `json:"category"`
	ExpectedFix     string      `json:"expected_fix"`
	ExpectedOutcome string      `json:"expected_outcome"`
	SourceRun       string      `json:"source_run"`
	Partial         bool        `json:"partial,omitempty"` // no TSDB: only recorded query results
	Runs            []ReplayRun `json:"runs"`
	OK              int         `json:"ok"`
}

type ReplayRun struct {
	Repeat    int               `json:"repeat"`
	Primary   IncidentResult    `json:"primary"`
	Incidents []IncidentResult  `json:"incidents"`
	Verdict   string            `json:"verdict"` // gate / plugin / final state, one line
	Final     string            `json:"final"`   // pr | report-only | no-fix:<layer> | stuck:<state> | rejected
	OK        bool              `json:"ok"`
	WallSec   float64           `json:"wall_s"`
	Errors    []string          `json:"errors,omitempty"`
	Diffs     map[string]string `json:"diffs,omitempty"`   // incident → PR diff
	Skipped   bool              `json:"skipped,omitempty"` // not run (deadline): not scored
}

func (rp *replayer) run(ctx context.Context, fixtures []Fixture) (*ReplayReport, error) {
	rep := &ReplayReport{Label: rp.label, Started: time.Now().UTC(), N: rp.n, Model: rp.model}
	rep.Remedy, _ = gitOut(ctx, rp.repo, "rev-parse", "--short", "HEAD")
	if st, _ := gitOut(ctx, rp.repo, "status", "--porcelain", "--", "internal", "cmd", "rules"); st != "" {
		rep.Remedy += "+dirty"
	}
	byID := map[string]*Scenario{}
	for _, s := range rp.catalog {
		byID[s.ID] = s
	}
	type job struct {
		fi, rep int
	}
	var scored []Fixture
	for _, f := range fixtures {
		if !f.Scored() {
			rep.Pending = append(rep.Pending, f.Key())
			continue
		}
		scored = append(scored, f)
	}
	fixtures = scored
	results := make([]ReplayScenario, len(fixtures))
	scen := make([]*Scenario, len(fixtures))
	var jobs []job
	for i, f := range fixtures {
		s, err := scenarioOf(f, byID)
		if err != nil {
			return nil, err
		}
		scen[i] = s
		results[i] = ReplayScenario{ID: f.Key(), Scenario: f.Scenario, Regression: f.Regression(), Category: s.Category, ExpectedFix: s.Expect.Fix, ExpectedOutcome: s.Expect.Outcome,
			SourceRun: f.SourceRun, Partial: f.TSDB == "", Runs: make([]ReplayRun, rp.n)}
		if f.Label != nil {
			results[i].LabelSource = f.Label.Source
		}
		if sd := rp.snaps[f.Scenario]; sd != "" { // which frozen evidence this replay used, and how
			if man, err := loadManifest(sd); err == nil {
				results[i].SnapshotID, results[i].EvidenceMode = man.SnapshotID, "SNAPSHOT_REPLAY_FIXED"
			}
		}
		if f.TSDB != "" {
			if _, err := rp.prom(ctx, f.TSDB); err != nil {
				return nil, err
			}
		}
		for k := 0; k < rp.n; k++ {
			jobs = append(jobs, job{i, k})
		}
	}
	// repeat-major order: every scenario once before any twice (an interrupted replay still covers all)
	sort.SliceStable(jobs, func(a, b int) bool { return jobs[a].rep < jobs[b].rep })
	ch := make(chan job)
	var wg sync.WaitGroup
	for w := 0; w < max(rp.jobs, 1); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range ch {
				f := fixtures[j.fi]
				if !rp.deadline.IsZero() && time.Now().After(rp.deadline) {
					rp.mu.Lock()
					results[j.fi].Runs[j.rep] = ReplayRun{Repeat: j.rep + 1, Skipped: true, Final: "skipped", Verdict: "没跑(过了截止时间)"}
					rp.mu.Unlock()
					log.Printf("replay %s #%d: skipped (deadline %s)", f.Key(), j.rep+1, rp.deadline.Format("15:04"))
					continue
				}
				rr := rp.replayScenario(ctx, scen[j.fi], f, j.rep+1)
				rp.mu.Lock()
				results[j.fi].Runs[j.rep] = rr
				rp.mu.Unlock()
				log.Printf("replay %s #%d: %s → %s (%s) %.0fs", f.Key(), j.rep+1, orDash(rr.Primary.Category), rr.Final, map[bool]string{true: "ok", false: "miss"}[rr.OK], rr.WallSec)
			}
		}()
	}
	for _, j := range jobs {
		ch <- j
	}
	close(ch)
	wg.Wait()
	for i := range results {
		var runs []ReplayRun
		for _, r := range results[i].Runs {
			if r.Skipped {
				continue
			}
			runs = append(runs, r)
			if r.OK {
				results[i].OK++
			}
		}
		results[i].Runs = runs
	}
	rep.Results = results
	rep.Finished = time.Now().UTC()
	return rep, nil
}

// replayScenario: every first-wave incident of the fixture, each in its own fresh platform (they do not see each
// other: no cross-incident dedupe), then the scenario's primary incident as the live runner picks it.
func (rp *replayer) replayScenario(ctx context.Context, s *Scenario, f Fixture, repeat int) ReplayRun {
	start := time.Now()
	rr := ReplayRun{Repeat: repeat, Diffs: map[string]string{}}
	var incs []port.Incident
	lastErr := map[string]string{}
	for _, fi := range f.Incidents {
		if rp.mapper != nil && fi.Symptom.Source == "prometheus-alerts" && rp.mapper.Kind(fi.Symptom.Labels) == "" {
			rr.Errors = append(rr.Errors, fi.ID+": 告警被 intake 规则忽略, 不回放")
			continue
		}
		inc, diff, errs := rp.replayIncident(ctx, s, f, fi)
		rr.Errors = append(rr.Errors, errs...)
		if inc != nil && len(errs) > 0 {
			_, e, _ := strings.Cut(errs[len(errs)-1], ": ")
			lastErr[inc.ID] = e
		}
		if inc != nil {
			incs = append(incs, *inc)
			if diff != "" {
				rr.Diffs[inc.ID] = diff
			}
		}
	}
	rr.WallSec = time.Since(start).Round(time.Second).Seconds()
	if len(incs) == 0 {
		rr.Final, rr.Verdict = "none", "没有事件(回放失败)"
		return rr
	}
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
	for _, inc := range incs {
		ir := incidentResult(s, inc, nil, inc.CreatedAt)
		if ir.Reason == "" {
			ir.Reason = lastErr[inc.ID] // what kept it from moving on (plugin refusal, forge error ...)
		}
		rr.Incidents = append(rr.Incidents, ir)
		if pi < 0 || rank(ir) < rank(rr.Incidents[pi]) {
			pi = len(rr.Incidents) - 1
		}
	}
	p := rr.Incidents[pi]
	rr.Primary = p
	rr.Final, rr.Verdict = replayFinal(p)
	rr.OK = replayOK(s, p, rr.Final)
	return rr
}

// replayFinal: the incident's end state in replay terms, and a one-line verdict (gate / plugin / state).
func replayFinal(p IncidentResult) (string, string) {
	op := p.Fix
	if p.Mitigation != "" && (op == "" || p.PR != "" && strings.Contains(p.PR, "mitigation")) {
		op = p.Mitigation + i18n.T("op.mit")
	}
	switch {
	case p.PR != "":
		return "pr", i18n.T("rp.pr") + op
	case p.State == server.StateReportOnly:
		return "report-only", i18n.T("rp.report-only") + truncate(firstLine(p.Reason), 90)
	case p.State == server.StateNoFix && (p.Layer == "" || p.Layer == string(contract.L0NoFix)):
		return "no-fix:L0", i18n.T("zoo.outcome.no-fix")
	case p.State == server.StateNoFix:
		return "no-fix:" + p.Layer, i18n.T("rp.no-fix", p.Layer)
	case p.State == server.StateRejected:
		return "rejected", i18n.T("rp.rejected") + truncate(firstLine(p.Reason), 90)
	}
	return "stuck:" + p.State, i18n.T("rp.stuck", p.State) + truncate(firstLine(p.Reason), 90)
}

// replayOK: what a replay can confirm of the scenario's expectation. resolved / mitigated → the right op reached a
// PR (whether it works is not measurable here); no-fix → L0 with the right category; report-only → report-only.
func replayOK(s *Scenario, p IncidentResult, final string) bool {
	if !p.Correct {
		return false
	}
	expFix, expOutcome := s.expectFor(p.Category)
	fix := p.Fix == expFix
	switch expFix {
	case "": // a label that only knows the category (human: incorrect + actual)
		fix = true
	case "rollback":
		fix = p.Mitigation == "gitops/rollback"
	case "none":
		fix = p.Fix == "" && p.PR == ""
	}
	switch expOutcome {
	case "resolved", "mitigated":
		return fix && final == "pr"
	case "no-fix":
		return fix && final == "no-fix:L0"
	case "report-only":
		return final == "report-only"
	case "":
		return fix
	}
	return false
}

// scenarioOf: what a fixture is scored against. A per-run fixture: its catalog scenario. A regression fixture: a
// zoo-scenario label follows the catalog's current expectation (the scenario is the source of truth); otherwise
// the fixture's own expectation (human / verified-resolved).
func scenarioOf(f Fixture, byID map[string]*Scenario) (*Scenario, error) {
	if !f.Regression() {
		if s := byID[f.Scenario]; s != nil {
			return s, nil
		}
		return nil, fmt.Errorf("fixture %s: no such scenario", f.Scenario)
	}
	if f.Label != nil && f.Label.Source == regress.SourceZoo {
		if s := byID[f.Label.Scenario]; s != nil {
			return s, nil
		}
	}
	e := f.Expect
	if e == nil || e.Category == "" {
		return nil, fmt.Errorf("fixture %s: no expectation", f.Key())
	}
	s := &Scenario{ID: f.Key(), Category: e.Category, Accept: e.Accept}
	s.Target.Workload = e.Workload
	s.Expect.Fix, s.Expect.Outcome, s.Expect.Note = e.Fix, e.Outcome, e.Note
	if len(s.Accept) > 0 && !s.accepts(e.Category) {
		s.Accept = append(s.Accept, e.Category)
	}
	return s, nil
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	return s
}

// replayIncident: one incident in a fresh platform. Returns the incident as the store has it after the passes.
func (rp *replayer) replayIncident(ctx context.Context, s *Scenario, f Fixture, fi FixtureIncident) (*port.Incident, string, []string) {
	var errs []string
	dir, err := os.MkdirTemp(rp.replayDir, "run-")
	if err != nil {
		return nil, "", []string{err.Error()}
	}
	defer os.RemoveAll(dir)
	gitops := filepath.Join(dir, "gitops")
	ledger := filepath.Join(dir, "ledger")
	state := filepath.Join(dir, "state")
	for _, d := range []string{gitops, ledger, state} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, "", []string{err.Error()}
		}
	}
	_ = os.WriteFile(filepath.Join(ledger, "README.md"), []byte("# replay ledger\n"), 0o644)
	l := fixtureLane(f) // the lane the scenario ran in: its git steps changed that lane's files
	commits := gitopsHistory(f.Gitops, s, f.Storefront, l)
	if commits == nil {
		commits = []treeCommit{{"replay fixture " + f.Key(), f.Gitops}}
	}
	dates := commitDates(fi.Symptom, len(commits))
	for _, d := range []string{gitops, ledger} {
		hist := commits
		if d == ledger {
			hist = []treeCommit{{"replay fixture " + f.Key(), nil}}
		}
		if _, err := gitOut(ctx, d, "init", "-q", "-b", "main"); err != nil {
			return nil, "", []string{"git: " + err.Error()}
		}
		for i, c := range hist {
			if c.tree != nil {
				if err := writeTree(d, c.tree); err != nil {
					return nil, "", []string{err.Error()}
				}
			}
			if _, err := gitOut(ctx, d, "add", "-A"); err != nil {
				return nil, "", []string{"git: " + err.Error()}
			}
			cmd := exec.CommandContext(ctx, "git", "-C", d, "-c", "user.name=zoo replay", "-c", "user.email=zoo@localhost", "commit", "-qm", c.msg)
			if d == gitops && !dates[i].IsZero() {
				at := dates[i].Format(time.RFC3339)
				cmd.Env = append(os.Environ(), "GIT_AUTHOR_DATE="+at, "GIT_COMMITTER_DATE="+at)
			}
			if out, err := cmd.CombinedOutput(); err != nil {
				return nil, "", []string{"git commit: " + err.Error() + ": " + strings.TrimSpace(string(out))}
			}
		}
	}
	// the Prometheus the platform talks to: a proxy pinning the evaluation time of queries that carry none
	var upstream string
	if f.TSDB != "" {
		if upstream, err = rp.prom(ctx, f.TSDB); err != nil {
			return nil, "", []string{err.Error()}
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, "", []string{err.Error()}
	}
	srv := &http.Server{Handler: promProxy(upstream, fi), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	cfg, err := rp.renderConfig(dir, ln.Addr().(*net.TCPAddr).Port, f.TSDB != "", l, rp.snaps[f.Scenario])
	if err != nil {
		return nil, "", []string{err.Error()}
	}
	sym := pinnedSymptom(fi)
	sym.Target.Repo = ""
	symPath := filepath.Join(dir, "symptom.json")
	if err := writeJSON(symPath, sym); err != nil {
		return nil, "", []string{err.Error()}
	}
	logPath := filepath.Join(dir, "remedy.log")
	db := filepath.Join(state, "remedy.db")
	var last []port.Incident
	for pass := 0; pass < 3; pass++ {
		args := []string{"once", "--config", cfg}
		if pass == 0 {
			args = append(args, "--symptom", symPath)
		}
		rep, err := rp.once(ctx, args, logPath)
		if err != nil {
			errs = append(errs, fmt.Sprintf("pass %d: %v", pass+1, err))
		}
		for _, e := range rep.Errors {
			errs = append(errs, fmt.Sprintf("pass %d: %s", pass+1, e))
		}
		if last, err = incidents(ctx, db); err != nil {
			errs = append(errs, err.Error())
			break
		}
		moving := false
		for _, inc := range last {
			switch inc.State {
			case server.StateOpen, server.StateDiagnosing, server.StateDiagnosed, server.StateProposed:
				moving = true
			}
		}
		if !moving {
			break
		}
	}
	if len(last) == 0 {
		b, _ := os.ReadFile(logPath)
		return nil, "", append(errs, "no incident; log: "+tail(string(b), 600))
	}
	inc := last[0]
	if b, err := os.ReadFile(logPath); err == nil { // kept next to the results
		d := filepath.Join(rp.out, "logs", f.Key())
		if os.MkdirAll(d, 0o755) == nil {
			_ = os.WriteFile(filepath.Join(d, fmt.Sprintf("%s-%s.log", fi.ID, filepath.Base(dir))), b, 0o644)
			// the AI runs (ai.runs_dir in the zoo config): a miss can be traced turn by turn
			runs, _ := filepath.Glob(filepath.Join(state, "ai-runs", "*.json"))
			for _, p := range runs {
				if rb, err := os.ReadFile(p); err == nil {
					_ = os.WriteFile(filepath.Join(d, fmt.Sprintf("%s-%s-%s", fi.ID, filepath.Base(dir), filepath.Base(p))), rb, 0o644)
				}
			}
		}
	}
	diff := ""
	if inc.PR != nil {
		diff, _ = gitOut(ctx, gitops, "diff", "main..."+inc.PR.Branch)
	}
	return &inc, diff, errs
}

func (rp *replayer) once(ctx context.Context, args []string, logPath string) (server.Report, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	c := exec.CommandContext(ctx, filepath.Join(rp.bin, "remedy"), args...)
	var stdout strings.Builder
	c.Stdout = &stdout
	lf, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return server.Report{}, err
	}
	defer lf.Close()
	c.Stderr = lf
	runErr := c.Run()
	var rep server.Report
	if out := strings.TrimSpace(stdout.String()); out != "" {
		if err := json.Unmarshal([]byte(out), &rep); err != nil {
			return rep, fmt.Errorf("once output: %w", err)
		}
	}
	if runErr != nil && len(rep.Errors) == 0 {
		b, _ := os.ReadFile(logPath)
		return rep, fmt.Errorf("%v: %s", runErr, tail(string(b), 400))
	}
	return rep, nil
}

// renderConfig: the zoo's remedy config for one replayed incident — its own gitops repo / ledger / state, the
// proxy as Prometheus, no alert intake (the symptom comes from the fixture, already enriched: alert rule and
// recent change are in its annotations), no recent_change / signals lookup without a TSDB (same reason). @NS@ is
// the namespace of the fixture's lane.
func (rp *replayer) renderConfig(dir string, port int, tsdb bool, l lane, snap string) (string, error) {
	tpl := rp.config
	if tpl == "" {
		tpl = filepath.Join(rp.zoo, "remedy.zoo.yaml")
	}
	b, err := os.ReadFile(tpl)
	if err != nil {
		return "", err
	}
	if err := os.Symlink(rp.bin, filepath.Join(dir, "bin")); err != nil {
		return "", err
	}
	s := strings.NewReplacer("@W@", dir, "@REPO@", rp.repo, "@STATE@", filepath.Join(dir, "state"), "@PROM@", strconv.Itoa(port), "@NS@", l.ns(), "@MODEL@", rp.model, "@ADAPTER@", modelAdapter(), "@LANG@", rp.language).Replace(string(b))
	var m map[string]any
	if err := yaml.Unmarshal([]byte(s), &m); err != nil {
		return "", err
	}
	delete(m, "intake")
	delete(m, "regression")      // the replay's incidents are no new cases
	delete(m, "horizontal_scan") // nothing is verified in a replay
	delete(m, "kube_state")      // the API answers "now" (the live cluster, not the fixture's time): the recorded labels / text stay
	if snap != "" {              // frozen evidence: the sources answer from the snapshot through fake kubectl / psql
		self, _ := os.Executable()
		kc, pg, err := writeFakeBins(dir, self, snap)
		if err != nil {
			return "", err
		}
		man, err := loadManifest(snap)
		if err != nil {
			return "", err
		}
		// the live run's visibility, exactly: a source that was off live is off here, the flags are the live flags
		for _, sec := range []string{"logs", "kube_objects", "external_actors", "db_observe"} {
			live, on := man.Visibility[sec].(map[string]any)
			if !on {
				delete(m, sec)
				continue
			}
			sm := map[string]any{} // built from the live visibility alone: a flag the template has but the live run did not is gone
			m[sec] = sm
			for k, v := range live {
				sm[k] = v
			}
			switch sec {
			case "db_observe":
				sm["command"] = []any{pg}
			case "logs":
				sm["kubeconfig"], sm["kubectl"] = "snapshot", kc
			default:
				sm["kubeconfig"], sm["kubectl"] = "snapshot", kc
			}
		}
	} else {
		delete(m, "logs")            // same: container logs are "now"; the recorded labels / document stay
		delete(m, "kube_objects")    // live cluster objects: no snapshot, no source
		delete(m, "db_observe")      // the live database
		delete(m, "external_actors") // live custom resources
	}
	if !tsdb {
		delete(m, "recent_change") // the fixture's recorded record stays; with a TSDB it is looked up again
		delete(m, "signals")       // same: queries at fixed times relative to the symptom start, answerable only from a TSDB
		delete(m, "siblings")      // same
	}
	out, err := yaml.Marshal(m)
	if err != nil {
		return "", err
	}
	p := filepath.Join(dir, "remedy.yaml")
	return p, os.WriteFile(p, out, 0o644)
}

// promProxy: the fixture's Prometheus. With an upstream (TSDB replay): every request passes through, an instant
// query without a time gets the live diagnosis time. Without: instant queries are answered from the recorded
// results (exact expression), anything else is an empty vector.
func promProxy(upstream string, fi FixtureIncident) http.Handler {
	at := strconv.FormatFloat(float64(evalAt(fi).UnixMilli())/1000, 'f', 3, 64)
	if upstream != "" {
		u, _ := url.Parse(upstream)
		p := httputil.NewSingleHostReverseProxy(u)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/query" {
				q := r.URL.Query()
				if q.Get("time") == "" {
					q.Set("time", at)
					r.URL.RawQuery = q.Encode()
				}
			}
			p.ServeHTTP(w, r)
		})
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		expr := r.Form.Get("query")
		w.Header().Set("Content-Type", "application/json")
		ts, _ := strconv.ParseFloat(r.Form.Get("time"), 64)
		if ts == 0 {
			ts, _ = strconv.ParseFloat(at, 64)
		}
		rec, ok := fi.Recorded[expr]
		var result []map[string]any
		if ok && rec.Value != nil {
			result = recordedSeries(rec, ts)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"resultType": "vector", "result": result}})
	})
}

// recordedSeries: a recorded result back as vector samples — the series listing in Text when it has one
// (`name{a="b"} = 1` per line), else one unlabeled sample with the value.
func recordedSeries(rec contract.Recorded, ts float64) []map[string]any {
	var out []map[string]any
	for _, l := range strings.Split(rec.Text, "\n") {
		lhs, v, ok := strings.Cut(l, " = ")
		if !ok {
			continue
		}
		metric := map[string]string{}
		name, labels, _ := strings.Cut(lhs, "{")
		if name != "" {
			metric["__name__"] = name
		}
		for _, kv := range strings.Split(strings.TrimSuffix(labels, "}"), ",") {
			k, val, ok := strings.Cut(kv, "=")
			if ok {
				metric[strings.TrimSpace(k)] = strings.Trim(val, `"`)
			}
		}
		out = append(out, map[string]any{"metric": metric, "value": []any{ts, strings.TrimSpace(v)}})
	}
	if len(out) == 0 {
		out = append(out, map[string]any{"metric": map[string]string{}, "value": []any{ts, strconv.FormatFloat(*rec.Value, 'g', -1, 64)}})
	}
	return out
}

// prom: the replay Prometheus of a TSDB copy (docker, local port), started once per replayer from a fresh clone of
// the copy (Prometheus compacts what it opens; the copy itself stays untouched).
func (rp *replayer) prom(ctx context.Context, id string) (string, error) {
	rp.mu.Lock()
	defer rp.mu.Unlock()
	if u, ok := rp.proms[id]; ok {
		return u, nil
	}
	src := tsdbDir(rp.replayDir, id)
	if _, err := os.Stat(src); err != nil {
		return "", fmt.Errorf("tsdb %s: %w", id, err)
	}
	name := rp.promName(id)
	work := filepath.Join(rp.replayDir, "work", rp.label, id) // per replay: two replays never share a container or its data
	_ = exec.CommandContext(ctx, "docker", "rm", "-f", name).Run()
	_ = os.RemoveAll(work)
	if err := os.MkdirAll(filepath.Dir(work), 0o755); err != nil {
		return "", err
	}
	if out, err := exec.CommandContext(ctx, "cp", "-cR", src, work).CombinedOutput(); err != nil {
		if out2, err2 := exec.CommandContext(ctx, "cp", "-R", src, work).CombinedOutput(); err2 != nil {
			return "", fmt.Errorf("copy tsdb: %v %s %s", err2, out, out2)
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	args := append([]string{"run", "-d", "--rm", "--name", name, "-p", fmt.Sprintf("127.0.0.1:%d:9090", port)}, dockerUser()...)
	out, err := exec.CommandContext(ctx, "docker", append(args, "-v", work+":/prometheus", promImage, "--storage.tsdb.path=/prometheus",
		"--storage.tsdb.retention.time=100y", "--config.file=/dev/null")...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("docker run prometheus: %v %s", err, out)
	}
	u := fmt.Sprintf("http://127.0.0.1:%d", port)
	for i := 0; i < 120; i++ {
		resp, err := http.Get(u + "/-/ready")
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode == 200 {
				rp.proms[id] = u
				log.Printf("replay prometheus %s: %s (tsdb %s)", name, u, id)
				return u, nil
			}
		}
		time.Sleep(time.Second)
	}
	return "", fmt.Errorf("replay prometheus %s not ready", name)
}

// promName: the replay Prometheus container of a TSDB copy, per replay label.
func (rp *replayer) promName(id string) string {
	return "remedy-replay-prom-" + strings.NewReplacer("/", "-", ".", "-", "_", "-").Replace(rp.label+"-"+id)
}

// stop removes the replay Prometheus containers (and their data copies).
func (rp *replayer) stop() {
	rp.mu.Lock()
	defer rp.mu.Unlock()
	for id := range rp.proms {
		_ = exec.Command("docker", "rm", "-f", rp.promName(id)).Run()
		_ = os.RemoveAll(filepath.Join(rp.replayDir, "work", rp.label, id))
	}
	rp.proms = map[string]string{}
}

// ---------------------------------------------------------------- report

func dist(xs []string) string {
	c := map[string]int{}
	var keys []string
	for _, x := range xs {
		if x == "" {
			x = "—"
		}
		if c[x] == 0 {
			keys = append(keys, x)
		}
		c[x]++
	}
	sort.SliceStable(keys, func(a, b int) bool { return c[keys[a]] > c[keys[b]] })
	var parts []string
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s×%d", k, c[k]))
	}
	return strings.Join(parts, ", ")
}

func replaySummary(r *ReplayReport) string {
	var b strings.Builder
	w := func(f string, a ...any) { fmt.Fprintf(&b, f, a...) }
	w(i18n.T("rp.h1"), r.Label)
	w(i18n.T("rp.run"), r.Remedy, r.Model, r.N,
		r.Started.Local().Format("01-02 15:04"), r.Finished.Local().Format("15:04"), r.Finished.Sub(r.Started).Round(time.Second))
	w("- fixtures: `%s`\n", r.Fixtures)
	b.WriteString(i18n.T("rp.limits"))
	ok, tot := 0, 0
	for _, s := range r.Results {
		ok += s.OK
		tot += len(s.Runs)
	}
	w(i18n.T("rp.score"), ok, tot, len(r.Results), r.N)
	if len(r.Pending) > 0 {
		w(i18n.T("rp.pending"), len(r.Pending), strings.Join(r.Pending, ", "))
	}
	var usd float64
	var tin, tout, calls int
	for _, s := range r.Results {
		for _, run := range s.Runs {
			for _, ir := range run.Incidents {
				usd, tin, tout, calls = usd+ir.CostUSD, tin+ir.TokensIn, tout+ir.TokensOut, calls+ir.AICalls
			}
		}
	}
	if calls > 0 {
		w(i18n.T("rp.ai"), calls, tin, tout, usd)
	}
	b.WriteString(i18n.T("rp.table"))
	for _, s := range r.Results {
		var cats, ops, verdicts []string
		var wall float64
		for _, run := range s.Runs {
			cat := run.Primary.Category
			if run.Primary.By != "" && cat == "" {
				cat = i18n.T("rp.no-conclusion")
			}
			if run.Primary.By == "rule" {
				cat += "[rule]"
			}
			cats = append(cats, cat)
			op := run.Primary.Fix
			if run.Primary.Mitigation != "" {
				op = strings.TrimSpace(op + i18n.T("rp.mit") + run.Primary.Mitigation)
			}
			ops = append(ops, op)
			verdicts = append(verdicts, run.Verdict)
			wall += run.WallSec
		}
		name := s.ID
		if s.Partial {
			name += i18n.T("rp.partial")
		}
		if s.Regression {
			name += i18n.T("rp.regression", orDash(s.LabelSource))
		}
		w("| %s | %s / %s / %s | %s | %s | %s | %d/%d | %.0fs |\n", name, s.Category, fixName(s.ExpectedFix), outcomeName(s.ExpectedOutcome),
			mdCell(dist(cats)), mdCell(dist(ops)), mdCell(dist(verdicts)), s.OK, len(s.Runs), wall/float64(max(len(s.Runs), 1)))
	}
	b.WriteString(i18n.T("rp.each"))
	for _, s := range r.Results {
		for _, run := range s.Runs {
			for _, ir := range run.Incidents {
				w("| %s | %d | %s | %s %s | %s %s %s | %s | %s | %s | %s |\n", s.ID, run.Repeat, ir.ID, ir.Kind, ir.Target, orDash(ir.Category), ir.Layer, ir.By,
					orDash(ir.Fix), orDash(ir.Mitigation), ir.State, mdCell(truncate(firstLine(ir.Reason), 140)))
			}
		}
	}
	return b.String()
}

// replayMain: -make-fixtures / -replay.
// replayOpts: the regression-fixture options of replayMain.
type replayOpts struct {
	deadline   string // replay: no job starts after it (HH:MM / RFC3339)
	capture    string // capture regression fixtures from this per-run fixture directory (into regression)
	regression string // the regression fixture directory
	origin     string // capture: why (free text, e.g. "2f misses #1-#3")
}

func replayMain(r *runner, mkFix string, doReplay bool, fixtures, replayDir, tsdbID, label string, n, jobs, maxPer int, ids []string, ro replayOpts) error {
	ctx := context.Background()
	log.SetFlags(log.Ltime)
	for _, p := range []*string{&r.zoo, &r.repo} {
		a, err := filepath.Abs(*p)
		if err != nil {
			return err
		}
		*p = a
	}
	if replayDir == "" {
		if r.work == "" {
			return fmt.Errorf("-replay-dir or -work is required")
		}
		replayDir = filepath.Join(r.work, "replay")
	}
	if ro.capture != "" {
		if ro.regression == "" {
			return fmt.Errorf("-capture-regression needs -regression (the regression fixture directory)")
		}
		catalog, err := loadScenarios(scenarioDir(r.zoo, r.set))
		if err != nil {
			return err
		}
		made, err := captureFromFixtures(ctx, ro.capture, ro.regression, replayDir, catalog, ids, ro.origin)
		for _, m := range made {
			log.Printf("regression fixture %s", m)
		}
		return err
	}
	if fixtures == "" {
		return fmt.Errorf("-fixtures is required")
	}
	catalog, err := loadScenarios(scenarioDir(r.zoo, r.set))
	if err != nil {
		return err
	}
	pick := func(id string) bool {
		if len(ids) == 0 {
			return true
		}
		for _, x := range ids {
			if x == id {
				return true
			}
		}
		return false
	}
	if mkFix != "" {
		if r.work == "" {
			return fmt.Errorf("-work is required (its gitops repo has tag baseline)")
		}
		var cat []*Scenario
		for _, s := range catalog {
			if pick(s.ID) {
				cat = append(cat, s)
			}
		}
		made, err := makeFixtures(ctx, mkFix, fixtures, filepath.Join(r.work, "gitops"), replayDir, tsdbID, cat, maxPer)
		for _, m := range made {
			log.Printf("fixture %s", m)
		}
		return err
	}
	var all []Fixture
	snaps := map[string]string{}
	for _, d := range strings.Split(fixtures, ",") { // several directories: e.g. a run's fixtures + the regression set
		if d = strings.TrimSpace(d); d == "" {
			continue
		}
		if ids, err := unpackFixtureTSDB(ctx, d, replayDir); err != nil { // collected TSDB packs (fixturepack.go)
			return err
		} else if len(ids) > 0 {
			log.Printf("unpacked tsdb %s into %s", strings.Join(ids, ", "), filepath.Join(replayDir, "tsdb-keep"))
		}
		some, err := loadFixtures(d)
		if err != nil {
			return err
		}
		for _, f := range some {
			if sd := filepath.Join(d, f.Scenario+".snapshot"); dirExists(sd) {
				if _, err := verifySnapshot(sd); err != nil { // a snapshot whose content does not match its manifest is not replayed
					return fmt.Errorf("snapshot %s: %w", sd, err)
				}
				snaps[f.Scenario] = sd
			}
		}
		all = append(all, some...)
	}
	var fs []Fixture
	for _, f := range all {
		if pick(f.Scenario) || pick(f.Key()) || (f.Label != nil && pick(f.Label.Scenario)) {
			fs = append(fs, f)
		}
	}
	if len(fs) == 0 {
		return fmt.Errorf("no fixtures in %s", fixtures)
	}
	if r.out == "" {
		return fmt.Errorf("-out is required")
	}
	if label == "" {
		label = time.Now().Format("20060102-1504")
	}
	out := filepath.Join(r.out, label)
	if err := os.MkdirAll(out, 0o755); err != nil {
		return err
	}
	lf, err := os.OpenFile(filepath.Join(out, "replay.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer lf.Close()
	log.SetOutput(io.MultiWriter(os.Stderr, lf))
	bin := filepath.Join(replayDir, "bin", label) // per replay: a running replay keeps its binaries
	if err := os.MkdirAll(bin, 0o755); err != nil {
		return err
	}
	if b, err := exec.CommandContext(ctx, "go", "build", "-C", r.repo, "-o", bin+"/", "./cmd/remedy", "./cmd/remedy-fixer-gitops").CombinedOutput(); err != nil {
		return fmt.Errorf("build: %v %s", err, b)
	}
	if os.Getenv("OLLAMA_URL") == "" {
		os.Setenv("OLLAMA_URL", "http://127.0.0.1:11434")
	}
	rp := &replayer{zoo: r.zoo, repo: r.repo, out: out, replayDir: replayDir, bin: bin, config: r.config, model: r.model, language: r.language, n: n, jobs: jobs,
		label: label, catalog: catalog, proms: map[string]string{}, snaps: snaps}
	if ro.deadline != "" {
		if rp.deadline, err = parseDeadline(ro.deadline, time.Now()); err != nil {
			return err
		}
	}
	defer rp.stop()
	if err := rp.loadMapper(); err != nil {
		return err
	}
	rep, err := rp.run(ctx, fs)
	if err != nil {
		return err
	}
	rep.Fixtures = fixtures
	if err := writeJSON(filepath.Join(out, "replay.json"), rep); err != nil {
		return err
	}
	sum := replaySummary(rep)
	if err := os.WriteFile(filepath.Join(out, "summary.md"), []byte(sum), 0o644); err != nil {
		return err
	}
	fmt.Println(sum)
	return nil
}

// recordFixtures: after a live run, keep what a replay needs — a copy of the zoo Prometheus's TSDB (from the k3d
// node: the Prometheus image has no shell) under <work>/replay/tsdb/<id>, and one fixture per scenario under
// <out>/fixtures. Best effort: a failure is logged, the run's results stand.
func (r *runner) recordFixtures(ctx context.Context, catalog []*Scenario) {
	pt := newPhaseTimer()
	defer func() { pt.mark("rest"); log.Printf("record fixtures phases: %s", phasesString(pt.list())) }()
	id := time.Now().Format("2006-01-02-1504")
	dst := filepath.Join(r.work, "replay", "tsdb", id)
	// the head's oldest sample, read before the copy: a young Prometheus has no block yet, only the WAL
	headMin, herr := r.headMinTime()
	if herr != nil {
		log.Printf("record fixtures: tsdb head min time: %v (coverage judged by blocks only)", herr)
	}
	pt.mark("head")
	uid, err := r.kubectl(ctx, "-n", "monitoring", "get", "pod", "prometheus-kps-prometheus-0", "-o", "jsonpath={.metadata.uid}")
	if err == nil && uid != "" {
		src := "/var/lib/kubelet/pods/" + uid + "/volumes/kubernetes.io~empty-dir/prometheus-kps-prometheus-db"
		if err = os.MkdirAll(dst, 0o755); err == nil {
			cmd := fmt.Sprintf("docker exec %s-server-0 tar -C %q -cf - --exclude=lock --exclude=queries.active . | tar -C %q -xf -", wantContext, src, dst)
			if out, e := exec.CommandContext(ctx, "bash", "-o", "pipefail", "-c", cmd).CombinedOutput(); e != nil {
				err = fmt.Errorf("%v: %s", e, tail(string(out), 300))
			}
		}
	}
	if err != nil {
		log.Printf("record fixtures: tsdb copy: %v (fixtures get recorded results only)", err)
		_ = os.RemoveAll(dst)
		id = ""
	} else {
		log.Printf("record fixtures: tsdb copy %s", dst)
		if herr == nil {
			if e := writeCopyMeta(dst, headMin); e != nil {
				log.Printf("record fixtures: tsdb copy meta: %v", e)
			}
		}
		pt.mark("copy")
		pruneTSDB(filepath.Join(r.work, "replay", "tsdb"), 7)
		pt.mark("prune")
	}
	made, err := makeFixtures(ctx, r.out, filepath.Join(r.out, "fixtures"), r.gitops(), filepath.Join(r.work, "replay"), id, catalog, 3)
	if err != nil {
		log.Printf("record fixtures: %v", err)
	}
	pt.mark("make")
	log.Printf("record fixtures: %d fixtures in %s", len(made), filepath.Join(r.out, "fixtures"))
	if id != "" && len(made) > 0 && fixtureTSDBOn() { // the copy packed with the fixtures (fixturepack.go): collected with the results
		if p, err := packRunTSDB(ctx, filepath.Join(r.work, "replay"), filepath.Join(r.out, "fixtures"), id, made); err != nil {
			log.Printf("record fixtures: tsdb pack: %v (the fixtures name a copy left on this machine)", err)
		} else if fi, err := os.Stat(p); err == nil {
			log.Printf("record fixtures: tsdb pack %s (%d MB)", p, fi.Size()>>20)
		}
		pt.mark("pack")
	}
	if id != "" {
		r.captureMisses(ctx, catalog)
	}
}

// headMinTime: data.headStats.minTime of the zoo Prometheus (/api/v1/status/tsdb), unix ms.
func (r *runner) headMinTime() (int64, error) {
	if err := r.ensurePF(); err != nil {
		return 0, err
	}
	cl := &http.Client{Timeout: 20 * time.Second}
	resp, err := cl.Get(r.promURL() + "/api/v1/status/tsdb")
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	return parseHeadMinTime(resp.Body)
}

// parseHeadMinTime reads data.headStats.minTime from a /api/v1/status/tsdb response. An empty head reports
// MaxInt64 (or nothing): no usable time.
func parseHeadMinTime(rd io.Reader) (int64, error) {
	var body struct {
		Status string `json:"status"`
		Error  string `json:"error"`
		Data   struct {
			HeadStats struct {
				MinTime int64 `json:"minTime"`
				MaxTime int64 `json:"maxTime"`
			} `json:"headStats"`
		} `json:"data"`
	}
	if err := json.NewDecoder(rd).Decode(&body); err != nil {
		return 0, err
	}
	if body.Status != "success" {
		return 0, fmt.Errorf("prometheus: %s", body.Error)
	}
	h := body.Data.HeadStats
	if h.MinTime <= 0 || h.MaxTime <= 0 || h.MinTime > h.MaxTime {
		return 0, fmt.Errorf("empty head (minTime %d, maxTime %d)", h.MinTime, h.MaxTime)
	}
	return h.MinTime, nil
}

var runCopyRe = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}(-[0-9]{4})?$`)

// pruneTSDB keeps the newest keep copies (each is a few hundred MB).
func pruneTSDB(dir string, keep int) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var names []string
	for _, e := range ents {
		// only the per-run copies (2026-12-02-1401): regress/ holds the regression fixtures' slices (kept)
		if e.IsDir() && runCopyRe.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	for len(names) > keep {
		_ = os.RemoveAll(filepath.Join(dir, names[0]))
		log.Printf("record fixtures: pruned tsdb copy %s", names[0])
		names = names[1:]
	}
}

// evalAt: the instant the live pass looked at the system — the symptom's own evaluation time (fixtures collected
// since design §4.2「证据的时刻」), else the live diagnosis time.
func evalAt(fi FixtureIncident) time.Time {
	if t := contract.EvalAt(fi.Symptom); !t.IsZero() {
		return t
	}
	return fi.EvalAt
}

// pinnedSymptom: the fixture's symptom carrying its evaluation time, so the replayed diagnosis evaluates its
// queries (AI claims included) at the same instant as live, every repeat (the server keeps a handed-in time).
func pinnedSymptom(fi FixtureIncident) contract.Symptom {
	sy := fi.Symptom
	ann := make(map[string]string, len(sy.Annotations)+1)
	for k, v := range sy.Annotations {
		ann[k] = v
	}
	delete(ann, contract.AnnotationEvalPinned)
	ann[contract.AnnotationEvalAt] = evalAt(fi).UTC().Format(time.RFC3339)
	sy.Annotations = ann
	return sy
}

// commitDates: when the replay's gitops commits are dated, as the zoo made them before the symptom: the baseline a
// day before; the last scenario commit when the live run saw it (symptom start − remedy_repo_commit_lead_seconds,
// the repository fact of the live run), else just before the rollout the fixture recorded (the zoo syncs right after
// a commit; symptom start − remedy_change_lead_seconds − 30 s), else 5 minutes before the symptom. The commit time
// decides whether the platform takes the commit as the change behind the symptom (its rollout must follow it within
// the sync window: 2026-12-09, a commit dated from the pod change lead missed it and the live revert-change did not
// replay). A one-commit tree is the baseline. Zero times without a symptom start (git then uses now).
func commitDates(sym contract.Symptom, n int) []time.Time {
	out := make([]time.Time, n)
	if sym.StartsAt.IsZero() || n == 0 {
		return out
	}
	out[0] = sym.StartsAt.Add(-24 * time.Hour)
	step := sym.StartsAt.Add(-5 * time.Minute)
	if lead, err := strconv.ParseInt(sym.Target.Labels[contract.LabelRepoCommitLead], 10, 64); err == nil && lead >= 0 {
		step = sym.StartsAt.Add(-time.Duration(lead) * time.Second)
	} else if lead, err := strconv.ParseInt(sym.Target.Labels[contract.LabelChangeLead], 10, 64); err == nil && lead >= 0 {
		step = sym.StartsAt.Add(-time.Duration(lead)*time.Second - 30*time.Second)
	}
	for i := 1; i < n; i++ {
		out[i] = step.Add(time.Duration(i-n+1) * time.Second) // in order, the last one at step
	}
	return out
}

// treeCommit: one commit of the replay's gitops repository.
type treeCommit struct {
	msg  string
	tree map[string]string
}

// gitopsHistory: the fixture's gitops tree as the zoo's history had it — the baseline (the scenario's git steps
// undone), then one commit per git step with its message — so a revert of the change that brought the fault in
// (gitops revert-change) replays as it ran live. nil when the scenario made no git change or its steps do not undo
// to exactly the fixture's tree (the tree is then replayed as one commit, as before). The steps are mapped to the
// lane the fixture was recorded in (its files, its namespace), as gitopsTree applied them.
func gitopsHistory(tree map[string]string, s *Scenario, tag string, l lane) []treeCommit {
	if s == nil {
		return nil
	}
	var steps []*GitStep
	for _, st := range s.Inject.Steps {
		if st.Git != nil {
			steps = append(steps, st.Git)
		}
	}
	if len(steps) == 0 || len(tree) == 0 {
		return nil
	}
	sub := strings.NewReplacer("@TAG@", tag, "@NS@", l.ns())
	copyTree := func(t map[string]string) map[string]string {
		c := make(map[string]string, len(t))
		for k, v := range t {
			c[k] = v
		}
		return c
	}
	// apply / undo one step on t; false when a replacement does not occur exactly once
	edit := func(t map[string]string, g *GitStep, undo bool) bool {
		file := l.file(g.File)
		text, ok := t[file]
		if !ok {
			return false
		}
		rs := g.Replace
		for i := range rs {
			r := rs[i]
			from, to := sub.Replace(r.Old), sub.Replace(r.New)
			if undo {
				r = rs[len(rs)-1-i]
				from, to = sub.Replace(r.New), sub.Replace(r.Old)
			}
			if strings.Count(text, from) != 1 {
				return false
			}
			text = strings.Replace(text, from, to, 1)
		}
		t[file] = text
		return true
	}
	base := copyTree(tree)
	for i := len(steps) - 1; i >= 0; i-- {
		if !edit(base, steps[i], true) {
			return nil
		}
	}
	out := []treeCommit{{"zoo baseline: storefront " + tag, base}}
	cur := base
	for _, g := range steps {
		cur = copyTree(cur)
		if !edit(cur, g, false) {
			return nil
		}
		out = append(out, treeCommit{sub.Replace(g.Message), cur})
	}
	if !reflect.DeepEqual(cur, tree) {
		return nil
	}
	return out
}
