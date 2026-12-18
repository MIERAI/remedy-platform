// Command runner: the fault zoo's scenario runner (e2e/zoo; started by `zoo.sh run`). For each scenario, one at a
// time: reset to baseline → inject → `remedy once` every pass (the runner plays the human: merges remedy's PRs in the
// zoo's gitops repo and applies main, like Argo CD) → wait for the outcome → record → clean up. Scores go to
// <out>/results.json and <out>/summary.md; each diagnosis is labeled in the zoo's own ledger from the scenario's
// ground truth (zoo/synthetic, never the real ledger).
//
// Everything it changes is the zoo's own: the k3d cluster (KUBECONFIG must point at it; the runner refuses any other
// context), the gitops repo <work>/gitops, the ledger <work>/ledger.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MIERAI/remedy-platform/internal/forge/localgit"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/server"
	"github.com/MIERAI/remedy-platform/internal/store"
)

const (
	ns     = "storefront-zoo"
	loadNS = "zoo-load"
)

// lane: one copy of storefront the runner can run a scenario in (namespace storefront-<env>, overlay
// storefront/overlays/<env>, its own base so a git step of one lane never touches the other). Lane zoo is the
// original; zoob is added by `zoo.sh lanes` for parallel runs.
type lane struct {
	env, base string // overlay / environment name; base dir in the gitops repo
}

var lanes = []lane{{"zoo", "storefront/base"}, {"zoob", "storefront/base-zoob"}, {"zooc", "storefront/base-zooc"}}

func (l lane) ns() string { return "storefront-" + l.env }

// paths: what a reset restores and a scenario may change in the gitops repo.
func (l lane) paths() []string { return []string{l.base, "storefront/overlays/" + l.env} }

// file: a scenario file path (written for lane zoo) in this lane.
func (l lane) file(f string) string {
	switch {
	case strings.HasPrefix(f, "storefront/base/"):
		return l.base + "/" + strings.TrimPrefix(f, "storefront/base/")
	case strings.HasPrefix(f, "storefront/overlays/zoo/"):
		return "storefront/overlays/" + l.env + "/" + strings.TrimPrefix(f, "storefront/overlays/zoo/")
	}
	return f
}

type runner struct {
	ns                   string      // the lane's namespace
	lane                 lane        // the lane this runner instance works in
	gitMu                *sync.Mutex // the gitops repo is shared by the lanes
	zoo, work, repo, out string
	config               string
	tag                  string
	promPort             int
	model                string
	language             string // @LANG@ (remedy.yaml language) and the language of the summaries; "" = zh
	pass                 time.Duration
	pf                   *exec.Cmd
	pfMu                 *sync.Mutex         // the port-forward is shared by the lanes and the watchdog (watchdog.go)
	prs                  map[string][]string // incident → PR branches the runner merged (this scenario)
	dirty                bool                // the last scenario used Chaos Mesh: reset replaces the pods
	lastPhases           []phaseSec          // how long the parts of the last reset took (phases.go)
	maxAge               time.Duration       // the clean stamp of this lane may be this old (0 = ZOO_RESET_SKIP_MAX_AGE; spare lanes, pool.go)
	logf                 io.Writer
	regression           string // regression fixture directory ("" = live misses are not captured)
	set                  string // scenario set of a live run (main | heldout | …)
}

// defaultModel: the zoo's model when neither -model nor ZOO_MODEL says otherwise (README: model).
const defaultModel = "qwen3:8b"

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// wantContext: the kube context of the zoo cluster (k3d-<ZOO_CLUSTER>, default remedy-zoo).
var wantContext = "k3d-" + envOr("ZOO_CLUSTER", "remedy-zoo")

func main() {
	if code, ok := fakeMain(os.Args[1:]); ok { // the fake kubectl / psql of a replay (snapshot.go)
		os.Exit(code)
	}
	r := &runner{ns: ns, lane: lanes[0], gitMu: &sync.Mutex{}, pfMu: &sync.Mutex{}}
	flag.StringVar(&r.zoo, "zoo", "e2e/zoo", "the harness directory (scenarios/, remedy.zoo.yaml)")
	flag.StringVar(&r.work, "work", "", "zoo work dir (kubeconfig, gitops, ledger, bin)")
	flag.StringVar(&r.repo, "repo", ".", "remedy-platform checkout (rules, eval/ollama-model.py)")
	flag.StringVar(&r.out, "out", "", "results directory")
	flag.StringVar(&r.config, "config", "", "remedy config template (default <zoo>/remedy.zoo.yaml)")
	flag.StringVar(&r.tag, "tag", "", "image tag of the storefront build (@TAG@)")
	flag.IntVar(&r.promPort, "prom-port", 19190, "local port of the Prometheus port-forward")
	flag.StringVar(&r.model, "model", envOr("ZOO_MODEL", defaultModel), "Ollama model id (@MODEL@ in the config; default $ZOO_MODEL or "+defaultModel+")")
	flag.StringVar(&r.language, "language", os.Getenv("ZOO_LANGUAGE"), "output language of remedy and the summaries: zh (default), ja, en (@LANG@ in the config; default $ZOO_LANGUAGE)")
	flag.DurationVar(&r.pass, "pass", 20*time.Second, "pause between remedy passes")
	resetOnly := flag.Bool("reset", false, "only reset the zoo to its baseline (zoo.sh start), then exit")
	integBase := flag.Bool("integrity-baseline", false, "write the cluster integrity baseline from the cluster as it is now (it must be clean), then exit")
	integCheck := flag.Bool("integrity-check", false, "print what differs from the cluster integrity baseline (exit 1 when something does), then exit")
	checkOnly := flag.Bool("check", false, "only run the clean gate on lane zoo as it is (no reset; exit 1 when not clean), then exit")
	collectGit := flag.Bool("collect-git", false, "-collect-outcomes: make the directory a local git repository (init -b main when none) and commit the collected outcomes (and cases) on main, for learn / knowledge apply --ledger; nothing is pushed")
	collect := flag.String("collect-outcomes", "", "merge the outcomes (and, with ZOO_LEDGER_CASES=on, the cases) exported by ZOO_LEDGER_EXPORT=on under the run directories given as arguments into this experiment ledger directory (<dir>/outcomes/…, <dir>/cases/…), then exit")
	cmp := flag.String("compare", "", "write a stability table of the run directories given as arguments to this file, then exit")
	mkFix := flag.String("make-fixtures", "", "replay: make fixtures from this live run directory (into -fixtures), then exit")
	replay := flag.Bool("replay", false, "replay: re-run the post-alert pipeline from the fixtures in -fixtures (scenario ids as arguments filter), then exit")
	fixtures := flag.String("fixtures", "", "replay: fixture directory")
	replayDir := flag.String("replay-dir", "", "replay: work dir with tsdb/<id> copies (default <work>/replay)")
	tsdbID := flag.String("tsdb", "", "make-fixtures: id of the TSDB copy covering the run (<replay-dir>/tsdb/<id>)")
	nRep := flag.Int("n", 3, "replay: repeats per scenario")
	jobs := flag.Int("j", 2, "replay: scenarios replayed at once (the model serializes on the GPU anyway)")
	label := flag.String("label", "", "replay: name of this replay (output dir <out>/<label>)")
	maxPer := flag.Int("max-incidents", 3, "make-fixtures: first-wave incidents kept per scenario")
	deadline := flag.String("deadline", "", "no scenario starts after this time (RFC3339, or HH:MM local today/tomorrow); the running ones finish")
	set := flag.String("set", "main", "scenario set: main (scenarios/) | heldout (scenarios/heldout: ITBench-based, held out)")
	nLanes := flag.Int("lanes", 1, "scenarios run at once, each in its own namespace (2 needs `zoo.sh lanes`); exclusive scenarios run alone")
	spare := flag.Int("spare", envInt("ZOO_SPARE_LANES", 0), "hot-spare lanes on top of -lanes: a lane that ended is reset in the background and the next scenario takes one already reset (pool.go; also needs `zoo.sh lanes`)")
	capReg := flag.String("capture-regression", "", "make regression fixtures (labeled from the scenario catalog, TSDB sliced) from this per-run fixture directory into -regression (scenario ids as arguments filter), then exit")
	regDir := flag.String("regression", "", "the regression fixture directory (capture target; live runs add their misses to it)")
	origin := flag.String("origin", "", "capture-regression: where the fixtures come from (free text)")
	replayDeadline := flag.String("replay-deadline", "", "replay: no replay job starts after this time (HH:MM / RFC3339)")
	sanity := flag.String("verify-sanity", "", "verifier sanity: over the TSDB copy -tsdb, check that every live root fix of this run directory fails the resolved conditions just before it went live and holds them at the resolved decision; writes <dir>/verify-sanity.md, then exit")
	onlyFailing := flag.String("only-failing", "", "run only the scenarios that were not fully right in this earlier run (directory with results.json)")
	flag.Parse()
	if _, err := adapterFor(os.Getenv("ZOO_MODEL_BACKEND")); err != nil {
		log.Fatal(err)
	}
	if r.language != "" {
		l, err := i18n.Parse(r.language)
		if err != nil {
			log.Fatal(err)
		}
		i18n.Set(l) // the summaries; remedy gets it through @LANG@ (and inherits REMEDY_LANGUAGE)
	}
	r.regression = *regDir
	if *sanity != "" {
		rd := *replayDir
		if rd == "" {
			rd = filepath.Join(r.work, "replay")
		}
		rows, err := verifySanity(context.Background(), *sanity, rd, *tsdbID)
		if err != nil {
			log.Fatal(err)
		}
		md := sanityMarkdown(rows)
		if err := os.WriteFile(filepath.Join(*sanity, "verify-sanity.md"), []byte(md), 0o644); err != nil {
			log.Fatal(err)
		}
		fmt.Print(md)
		return
	}
	r.set = *set
	if *mkFix != "" || *replay || *capReg != "" {
		ro := replayOpts{deadline: *replayDeadline, capture: *capReg, regression: *regDir, origin: *origin}
		if err := replayMain(r, *mkFix, *replay, *fixtures, *replayDir, *tsdbID, *label, *nRep, *jobs, *maxPer, flag.Args(), ro); err != nil {
			log.Fatal(err)
		}
		return
	}
	if *collect != "" {
		n, err := collectOutcomes(*collect, flag.Args())
		if err != nil {
			log.Fatal(err)
		}
		log.Printf("%d outcome(s) collected into %s", n, *collect)
		if *collectGit {
			head, err := ledgerGit(*collect, fmt.Sprintf("collect %d outcome(s) from %d run dir(s)", n, flag.NArg()))
			if err != nil {
				log.Fatal(err)
			}
			log.Printf("ledger repository %s at %s", *collect, head)
		}
		return
	}
	if *cmp != "" {
		if err := compare(*cmp, flag.Args()); err != nil {
			log.Fatal(err)
		}
		return
	}
	if r.work == "" || (r.out == "" && !*checkOnly && !*integBase && !*integCheck) || (r.tag == "" && !*integBase && !*integCheck) {
		log.Fatal("-work, -out and -tag are required")
	}
	for _, p := range []*string{&r.zoo, &r.work, &r.repo, &r.out} {
		a, err := filepath.Abs(*p)
		if err != nil {
			log.Fatal(err)
		}
		*p = a
	}
	if *integBase || *integCheck {
		log.SetFlags(log.Ltime)
		if r.work == "" {
			log.Fatal("-work is required")
		}
		if cur, err := r.kubectl(context.Background(), "config", "current-context"); err != nil || cur != wantContext {
			log.Fatalf("KUBECONFIG must point at the zoo cluster (%s), got %q %v", wantContext, cur, err)
		}
		if *integBase {
			n, err := r.writeIntegrityBaseline(context.Background())
			if err != nil {
				log.Fatalf("integrity baseline: %v", err)
			}
			log.Printf("integrity baseline: %d objects written to %s", n, r.integrityPath())
			return
		}
		t0 := time.Now()
		ps := r.integrityProblems(context.Background())
		for _, p := range ps {
			log.Print(p)
		}
		log.Printf("integrity check: %d differences in %s", len(ps), time.Since(t0).Round(100*time.Millisecond))
		if len(ps) > 0 {
			os.Exit(1)
		}
		return
	}
	if *checkOnly {
		log.SetFlags(log.Ltime)
		if cur, err := r.kubectl(context.Background(), "config", "current-context"); err != nil || cur != wantContext {
			log.Fatalf("KUBECONFIG must point at the zoo cluster (%s), got %q %v", wantContext, cur, err)
		}
		defer r.stopPF()
		ps := r.gate(context.Background(), time.Time{})
		for _, p := range ps {
			log.Printf("gate: %s", p)
		}
		if len(ps) > 0 {
			r.stopPF()
			os.Exit(1)
		}
		log.Printf("gate: clean")
		return
	}
	if *resetOnly {
		log.SetFlags(log.Ltime)
		if cur, err := r.kubectl(context.Background(), "config", "current-context"); err != nil || cur != wantContext {
			log.Fatalf("KUBECONFIG must point at the zoo cluster (%s), got %q %v", wantContext, cur, err)
		}
		// every lane at the same time (the lanes are independent; batches run them side by side too): one after the
		// other they took twice as long, most of it each lane's own quiet wait (2026-12-13: 37 s + 37 s)
		rs := []*runner{r}
		for _, l := range lanes[1:] { // the other lanes, when `zoo.sh lanes` added them
			if _, err := r.kubectl(context.Background(), "get", "namespace", l.ns()); err != nil {
				continue
			}
			lr := *r
			lr.lane, lr.ns, lr.pf, lr.prs = l, l.ns(), nil, nil
			rs = append(rs, &lr)
		}
		errs := make([]error, len(rs))
		var wg sync.WaitGroup
		for i, lr := range rs {
			wg.Add(1)
			go func() { defer wg.Done(); errs[i] = lr.resetClean(context.Background(), "") }()
		}
		wg.Wait()
		for _, lr := range rs { // the forwards end after every lane: they share the port
			lr.stopPF()
		}
		failed := false
		for i, err := range errs {
			if err != nil {
				log.Printf("reset %s: %v", rs[i].ns, err)
				failed = true
			}
		}
		if failed {
			os.Exit(1)
		}
		log.Printf("reset: baseline, clean")
		return
	}
	all, err := loadScenarios(scenarioDir(r.zoo, *set))
	if err != nil {
		log.Fatal(err)
	}
	pick := all
	if flag.NArg() > 0 {
		pick = nil
		for _, id := range flag.Args() {
			found := false
			for _, s := range all {
				if s.ID == id || strings.TrimSuffix(filepath.Base(s.File), ".yaml") == id {
					pick, found = append(pick, s), true
				}
			}
			if !found {
				log.Fatalf("no scenario %s", id)
			}
		}
	}
	if *onlyFailing != "" {
		keep, err := failing(*onlyFailing)
		if err != nil {
			log.Fatal(err)
		}
		var p []*Scenario
		for _, s := range pick {
			if keep[s.ID] {
				p = append(p, s)
			}
		}
		pick = p
		log.Printf("only failing in %s: %d scenarios", *onlyFailing, len(pick))
	}
	if mergeKey, err = loadMergeKey(os.Getenv, scenarioDir(r.zoo, *set), pick); err != nil { // coldstartknobs.go
		log.Fatal(err)
	}
	if *nLanes < 1 || *nLanes > len(lanes) {
		log.Fatalf("-lanes 1..%d", len(lanes))
	}
	if *spare < 0 {
		*spare = 0
	}
	if *spare > 0 {
		*spare = r.usableSpare(*nLanes, *spare)
	}
	if err := os.MkdirAll(r.out, 0o755); err != nil {
		log.Fatal(err)
	}
	lf, err := os.OpenFile(filepath.Join(r.out, "runner.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		log.Fatal(err)
	}
	defer lf.Close()
	r.logf = io.MultiWriter(os.Stderr, lf)
	log.SetOutput(r.logf)
	log.SetFlags(log.Ltime)

	ctx := context.Background()
	if cur, err := r.kubectl(ctx, "config", "current-context"); err != nil || cur != wantContext {
		log.Fatalf("KUBECONFIG must point at the zoo cluster (%s), got %q %v", wantContext, cur, err)
	}
	defer r.stopPF()
	if err := r.seedLedger(ctx); err != nil { // coldstartknobs.go: ZOO_LEDGER_SEED
		log.Fatal(err)
	}
	run := Run{Started: time.Now().UTC(), Model: r.model, Tag: r.tag}
	run.Remedy, _ = gitOut(ctx, r.repo, "rev-parse", "--short", "HEAD")
	resultsPath := filepath.Join(r.out, "results.json")
	if b, err := os.ReadFile(resultsPath); err == nil { // a resumed run keeps the earlier scenarios
		var prev Run
		if json.Unmarshal(b, &prev) == nil {
			run = prev
		}
	}
	var stopAt time.Time
	if *deadline != "" {
		if stopAt, err = parseDeadline(*deadline, time.Now()); err != nil {
			log.Fatal(err)
		}
		log.Printf("deadline %s: no scenario starts after it", stopAt.Format(time.RFC3339))
	}
	late := startGate(stopAt, os.Getenv("ZOO_STOP_FILE"), os.Getenv("ZOO_UNRUN_FILE"), os.Getenv("ZOO_HOLD_WAIT_FILE"), 30*time.Second)
	var mu sync.Mutex // run, results.json, summary.md
	put := func(s *Scenario, res Result) {
		mu.Lock()
		defer mu.Unlock()
		run.put(res)
		run.Finished = time.Now().UTC()
		if err := writeJSON(resultsPath, run); err != nil {
			log.Printf("results: %v", err)
		}
		if err := os.WriteFile(filepath.Join(r.out, "summary.md"), []byte(summary(run, all)), 0o644); err != nil {
			log.Printf("summary: %v", err)
		}
		log.Printf("=== %s: detected=%v diagnosed=%s (%v) fix=%s pr=%v outcome=%s (want %s) recovered=%v",
			s.ID, res.Detected, res.Diagnosed, res.DiagnosisCorrect, res.FixProposed, res.PROpened, res.Outcome, res.ExpectedOutcome, res.Recovered)
	}
	// the lanes take their scenarios from one feed: the command line's list, then (ZOO_FEED_FILE) what the queue
	// controller appends while the run lives (2026-12-09)
	resolve := func(id string) *Scenario {
		for _, s := range all {
			if s.ID == id || strings.TrimSuffix(filepath.Base(s.File), ".yaml") == id {
				return s
			}
		}
		return nil
	}
	if *nLanes > 1 {
		pick = exclusiveLast(pick)
	}
	feed := newLaneFeed(pick, *nLanes, os.Getenv("ZOO_FEED_FILE"), os.Getenv("ZOO_IDLE_FILE"), os.Getenv("ZOO_STOP_FILE"), resolve,
		10*time.Second, feedIdleTimeout())
	var finishPool func()
	if *spare > 0 {
		finishPool = r.runWithSpares(ctx, feed, late, put, *nLanes, *spare)
	} else if *nLanes == 1 {
		for s := feed.next(); s != nil; s = feed.next() {
			if late(s) {
				continue
			}
			log.Printf("=== %s: %s", s.ID, s.Title)
			put(s, r.scenario(ctx, s))
		}
	} else {
		// lanes: each worker runs scenarios in its own namespace; an exclusive scenario holds every lane
		var excl sync.RWMutex
		var wg sync.WaitGroup
		for i := 0; i < *nLanes; i++ {
			lr := *r
			lr.lane, lr.ns, lr.pf, lr.prs = lanes[i], lanes[i].ns(), nil, nil
			wg.Add(1)
			go func(lr *runner) {
				defer wg.Done()
				defer lr.stopPF()
				for s := feed.next(); s != nil; s = feed.next() {
					if late(s) {
						continue
					}
					if s.Exclusive {
						excl.Lock()
					} else {
						excl.RLock()
					}
					log.Printf("=== %s [%s]: %s", s.ID, lr.ns, s.Title)
					res := lr.scenario(ctx, s)
					res.Notes = append(res.Notes, "lane "+lr.ns)
					if s.Exclusive {
						excl.Unlock()
					} else {
						excl.RUnlock()
					}
					put(s, res)
				}
			}(&lr)
		}
		wg.Wait()
	}
	if os.Getenv("ZOO_NO_FIXTURES") == "" {
		r.recordFixtures(ctx, all)
	}
	if finishPool != nil {
		log.Printf("reset after the last scenario: the lanes given back are being reset")
		finishPool() // every lane the run used is reset and stamped
		return
	}
	log.Printf("reset after the last scenario")
	r.resetLanes(ctx, *nLanes)
}

// resetLanes resets the first n lanes (each lane's last scenario leaves its own namespace behind; 2026-12-03 the
// final reset covered only lane zoo and zoob kept a bad image all day).
func (r *runner) resetLanes(ctx context.Context, n int) {
	// reset and gate: what the next batch finds is then a stamped, clean room that its first scenario need not reset (stamp.go)
	if err := r.resetClean(ctx, ""); err != nil {
		log.Printf("final reset %s: %v", r.ns, err)
	}
	for i := 1; i < n && i < len(lanes); i++ {
		lr := *r
		lr.lane, lr.ns, lr.pf, lr.prs, lr.dirty = lanes[i], lanes[i].ns(), nil, nil, true // its last scenario is unknown here: replace its pods
		if err := lr.resetClean(ctx, ""); err != nil {
			log.Printf("final reset %s: %v", lr.ns, err)
		}
		lr.stopPF()
	}
}

// ---------------------------------------------------------------- commands

func (r *runner) cmd(ctx context.Context, stdin string, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	c := exec.CommandContext(ctx, name, args...)
	if stdin != "" {
		c.Stdin = strings.NewReader(stdin)
	}
	out, err := c.CombinedOutput()
	s := strings.TrimSpace(string(out))
	if err != nil {
		return s, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, tail(s, 600))
	}
	return s, nil
}

func (r *runner) kubectl(ctx context.Context, args ...string) (string, error) {
	return r.cmd(ctx, "", "kubectl", args...)
}

// nsArgs: kubectl args in the zoo namespace unless they name one.
func nsArgs(args []string) []string { return nsArgsIn(ns, args) }

func nsArgsIn(namespace string, args []string) []string {
	for _, a := range args {
		if a == "-n" || strings.HasPrefix(a, "--namespace") || a == "-A" {
			return args
		}
	}
	return append([]string{"-n", namespace}, args...)
}

func gitOut(ctx context.Context, dir string, args ...string) (string, error) {
	c := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	out, err := c.CombinedOutput()
	s := strings.TrimSpace(string(out))
	if err != nil {
		return s, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, s)
	}
	return s, nil
}

func (r *runner) git(ctx context.Context, args ...string) (string, error) {
	return gitOut(ctx, r.gitops(), append([]string{"-c", "user.name=zoo harness", "-c", "user.email=zoo@localhost"}, args...)...)
}

func (r *runner) gitops() string { return filepath.Join(r.work, "gitops") }

func (r *runner) subst(s string) string {
	return strings.NewReplacer("@TAG@", r.tag, "@NS@", r.ns).Replace(s)
}

// gitStep: a scenario's commit in this lane's files (caller holds gitMu).
func (r *runner) gitStep(ctx context.Context, st Step) error {
	p := filepath.Join(r.gitops(), filepath.FromSlash(r.lane.file(st.Git.File)))
	b, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	s := string(b)
	for _, rp := range st.Git.Replace {
		old, nw := r.subst(rp.Old), r.subst(rp.New)
		if strings.Count(s, old) != 1 {
			return fmt.Errorf("git step: %q occurs %d times in %s (want 1)", old, strings.Count(s, old), r.lane.file(st.Git.File))
		}
		s = strings.Replace(s, old, nw, 1)
	}
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		return err
	}
	_, err = r.git(ctx, "commit", "-q", "-am", r.subst(st.Git.Message))
	return err
}

// step runs one scenario step.
func (r *runner) step(ctx context.Context, st Step) error {
	switch {
	case st.Git != nil:
		r.gitMu.Lock()
		err := r.gitStep(ctx, st)
		r.gitMu.Unlock()
		if err != nil {
			return err
		}
		return r.applyMain(ctx)
	case len(st.Kubectl) > 0:
		args := make([]string, len(st.Kubectl))
		for i, a := range st.Kubectl {
			args[i] = r.subst(a)
		}
		_, err := r.kubectl(ctx, nsArgsIn(r.ns, args)...)
		return err
	case st.Apply != "":
		_, err := r.cmd(ctx, r.subst(st.Apply), "kubectl", "apply", "-f", "-")
		return err
	case st.Create != "":
		_, err := r.cmd(ctx, r.subst(st.Create), "kubectl", "create", "-f", "-")
		return err
	case st.Delete != nil:
		// rendered: a literal @NS@ in the name matched nothing and --ignore-not-found hid it (residue.go)
		_, err := r.kubectl(ctx, deleteArgs(r.renderDelete(*st.Delete), r.ns, false)...)
		return err
	}
	return errors.New("empty step")
}

// applyMain: Argo CD's sync — apply the overlay from the gitops repo's main (checked out, clean), then wait for
// the rollouts (a bad change may never finish: that is not an error here).
func (r *runner) applyMain(ctx context.Context) error {
	r.gitMu.Lock()
	err := func() error {
		if st, err := r.git(ctx, "status", "--porcelain"); err != nil || st != "" {
			return fmt.Errorf("gitops repo not clean: %q %v", st, err)
		}
		if b, _ := r.git(ctx, "rev-parse", "--abbrev-ref", "HEAD"); b != "main" {
			return fmt.Errorf("gitops repo has %s checked out, not main", b)
		}
		_, err := r.kubectl(ctx, "apply", "-k", filepath.Join(r.gitops(), "storefront", "overlays", r.lane.env))
		return err
	}()
	r.gitMu.Unlock()
	if err != nil {
		return err
	}
	r.waitRollouts(ctx, 90*time.Second)
	return nil
}

func (r *runner) waitRollouts(ctx context.Context, d time.Duration) {
	done := make(chan struct{})
	ws := []string{"web", "api", "worker", "postgres", "postgres-exporter"}
	for _, w := range ws {
		go func() {
			_, _ = r.kubectl(ctx, "-n", r.ns, "rollout", "status", "deploy/"+w, "--timeout="+d.String())
			done <- struct{}{}
		}()
	}
	for range ws {
		<-done
	}
}

// ---------------------------------------------------------------- Prometheus

func (r *runner) stopPF() {
	if r.pf != nil && r.pf.Process != nil {
		_ = r.pf.Process.Kill()
		_ = r.pf.Wait()
		r.pf = nil
	}
}

func (r *runner) promURL() string { return fmt.Sprintf("http://127.0.0.1:%d", r.promPort) }

// ensurePF keeps a kubectl port-forward to the zoo's Prometheus open.
func (r *runner) ensurePF() error {
	if r.pfMu != nil {
		r.pfMu.Lock()
		defer r.pfMu.Unlock()
	}
	cl := &http.Client{Timeout: 3 * time.Second}
	if resp, err := cl.Get(r.promURL() + "/-/ready"); err == nil {
		resp.Body.Close()
		if resp.StatusCode == 200 {
			return nil
		}
	}
	r.stopPF()
	// the forward must not inherit the zoo lock (fds 3-9 of this process: a lock fd is among them): one that outlives the runner
	// would hold the lock for good (2026-12-12: a cluster blocked for four hours)
	c := exec.Command("sh", "-c", `exec kubectl "$@" 3>&- 4>&- 5>&- 6>&- 7>&- 8>&- 9>&-`, "sh",
		"-n", "monitoring", "port-forward", "svc/kps-prometheus", fmt.Sprintf("%d:9090", r.promPort))
	if err := c.Start(); err != nil {
		return err
	}
	r.pf = c
	for i := 0; i < 40; i++ {
		time.Sleep(500 * time.Millisecond)
		if resp, err := cl.Get(r.promURL() + "/-/ready"); err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return nil
			}
		}
	}
	return errors.New("prometheus port-forward not ready")
}

type series struct {
	Metric map[string]string `json:"metric"`
	Value  []any             `json:"value"`
}

func (r *runner) query(q string) ([]series, error) {
	if err := r.ensurePF(); err != nil {
		return nil, err
	}
	cl := &http.Client{Timeout: 20 * time.Second}
	resp, err := cl.Get(r.promURL() + "/api/v1/query?query=" + url.QueryEscape(q))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var body struct {
		Status string `json:"status"`
		Error  string `json:"error"`
		Data   struct {
			Result []series `json:"result"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, err
	}
	if body.Status != "success" {
		return nil, fmt.Errorf("prometheus: %s", body.Error)
	}
	return body.Data.Result, nil
}

// firing: alerts firing for the zoo namespace (alertname + the label that tells them apart).
func (r *runner) firing() ([]string, error) { return r.alertsIn("firing", time.Time{}) }

// ---------------------------------------------------------------- reset

// pruneStalePRMeta: forget the PR metadata (.git/remedy-prs) of branches the gitops repo no longer has. A reset that
// rolls the repo back and deletes the remedy/* branches (the queue's batch prologue does) leaves it behind, and a
// leftover "open" PR on a branch name makes every later proposal under that id only comment on a PR nobody can merge
// (2026-12-08, web-secret-key-renamed). Idempotent: with the metadata already gone (the prologue's own prune) it finds
// nothing. Never fatal: the proposer treats a PR without its branch as closed anyway. Caller holds gitMu.
func (r *runner) pruneStalePRMeta(ctx context.Context) {
	gone, err := localgit.PruneStale(ctx, r.gitops())
	if err != nil {
		log.Printf("reset: PR metadata prune: %v", err)
	}
	for _, b := range gone {
		log.Printf("reset: removed stale PR metadata of %s (branch no longer exists)", b)
	}
}

// resetAt: back to the baseline — the gitops repo's storefront/ as at tag baseline (a commit on main); the volume
// workloads (the database) rebuilt from empty volumes; no chaos objects, no fault ConfigMaps, no spike; applied;
// everything the overlay does not declare deleted (clean.go); no database session left; every workload restarted
// (fresh processes, fresh logs); then wait until no alert fires or is pending for the namespace. Returns the time of
// the sweep (a Job made before it is a leftover).
func (r *runner) resetAt(ctx context.Context) (time.Time, error) {
	r.dropStamp() // the room changes now; a finished reset and gate writes a new one (stamp.go)
	pt := newPhaseTimer()
	defer func() { pt.mark("quiet"); r.lastPhases = pt.list() }() // the last segment: the quiet polls (or where an error stopped it)
	r.gitMu.Lock()
	err := func() error {
		r.pruneStalePRMeta(ctx)
		paths := r.lane.paths()
		if _, err := r.git(ctx, append([]string{"diff", "--quiet", "baseline", "--"}, paths...)...); err == nil {
			return nil
		}
		if _, err := r.git(ctx, append([]string{"rm", "-rq", "--ignore-unmatch"}, paths...)...); err != nil {
			return err
		}
		if _, err := r.git(ctx, append([]string{"checkout", "baseline", "--"}, paths...)...); err != nil {
			return err
		}
		_, err := r.git(ctx, "commit", "-qm", "zoo: reset "+r.lane.env+" to baseline")
		return err
	}()
	r.gitMu.Unlock()
	if err != nil {
		return time.Time{}, err
	}
	pt.mark("git")
	// Chaos Mesh does not always undo everything when an experiment is deleted (seen 2026-12-01: a stressed api
	// container kept being throttled, the postgres pod kept its tc delay): after any chaos, give the daemon time
	// before the pods are replaced (every pod is, below).
	chaos, _ := r.kubectl(ctx, "-n", r.ns, "get", "stresschaos,networkchaos,podchaos", "-o", "name")
	for _, args := range [][]string{
		{"-n", r.ns, "delete", "stresschaos,networkchaos,podchaos", "--all", "--ignore-not-found"},
		{"-n", loadNS, "delete", "deployment", "spike", "--ignore-not-found"},
	} {
		if _, err := r.kubectl(ctx, args...); err != nil {
			log.Printf("reset: %v", err)
		}
	}
	r.sweepLoad(ctx)
	pt.mark("chaos")
	// undeclared objects first too: a quota or LimitRange left behind would block the pods the rebuild creates (a new
	// cluster has none, and its database is not rebuilt)
	fresh := freshCluster()
	if !fresh {
		r.sweep(ctx, time.Now())
	}
	pt.mark("sweep1")
	// the database is rebuilt, not undone: an empty volume, initdb, the apps' migrations (clean.go). Not on a cluster
	// that was just built (freshCluster, zoo.sh rebuild): its database is new already, and rebuilding it while the
	// load generator places orders fails a few of them; on a young cluster the 5m window holds too few good orders to
	// dilute them, so the order-intake burn alert held the quiet wait for 3 minutes (2026-12-13, against 20-65 s on a
	// cluster that has run a while).
	var vols []volumeWorkload
	if fresh {
		log.Printf("reset: the cluster was just built: its database, pods and sessions are new; not rebuilt, not restarted")
	} else {
		var err error
		if vols, err = r.dropVolumes(ctx); err != nil {
			return time.Time{}, fmt.Errorf("rebuild: %w", err)
		}
	}
	pt.mark("dropvol")
	if err := r.applyMain(ctx); err != nil {
		return time.Time{}, err
	}
	pt.mark("apply")
	r.restoreReplicas(ctx, vols)
	pt.mark("replicas")
	// declared vs actual: whatever the overlay does not declare (undeclared Jobs, CronJobs, chaos schedules, quotas,
	// policies, bare pods …) and every Job made before now
	swept := time.Now()
	r.sweep(ctx, swept)
	pt.mark("sweep2")
	if fresh {
		r.dirty = false // new pods: nothing of a last scenario in them
	}
	if strings.TrimSpace(chaos) != "" || r.dirty {
		log.Printf("reset: replacing pods after chaos (%s)", strings.Join(strings.Fields(chaos), " "))
		time.Sleep(15 * time.Second)
		r.dirty = false
	}
	pt.mark("chaoswait")
	r.waitRollouts(ctx, 150*time.Second)
	pt.mark("wait1")
	if fresh { // the database, its sessions and every process are new: the restarts below would only replace new pods
		pt.mark("sessions")
		pt.mark("restart")
		pt.mark("wait2")
		pt.mark("stale")
	} else {
		r.restartAll(ctx, vols, pt)
	}
	// pods with restarts (or not ready) carry the last scenario's history into restart-count queries
	out, err := r.kubectl(ctx, "-n", r.ns, "get", "pods", "-o", `jsonpath={range .items[*]}{.metadata.name} {.metadata.ownerReferences[0].kind} {range .status.containerStatuses[*]}{.restartCount}{" "}{.ready}{end}{"\n"}{end}`)
	if err == nil {
		for _, l := range strings.Split(out, "\n") {
			f := strings.Fields(l)
			if len(f) < 4 || f[1] == "Job" {
				continue
			}
			if f[2] != "0" || f[3] != "true" {
				_, _ = r.kubectl(ctx, "-n", r.ns, "delete", "pod", f[0], "--wait=false")
			}
		}
	}
	pt.mark("podfix")
	r.waitRollouts(ctx, 120*time.Second)
	pt.mark("wait3")
	// quiet: two polls in a row without an alert firing or pending (max 12 min). The multi-window burn alerts clear
	// within their short window (1m / 3m) once the SLI is good again, so alerts still there after a few minutes mean
	// the baseline itself is broken (state the reset did not undo): restart every workload once and keep waiting.
	start := time.Now()
	poll, confirm := quietTimes()
	var cleanSince time.Time // when the run of clean polls began
	var poked time.Time      // the last pokePrometheus (observed.go)
	deadline, restarted := start.Add(12*time.Minute), false
	var last []string
	lastKey := "-"
	for time.Now().Before(deadline) {
		tp := time.Now()
		f, err := r.alertsIn("firing|pending", swept)
		if err == nil && len(f) == 0 {
			if why := r.observed(); why != "" { // no alert because nothing looks yet is not quiet (observed.go)
				f = []string{"not observed: " + why}
			}
		}
		// a lane not observed yet, or an SLI metric absent: Prometheus may not have the newest config yet (a Probe made
		// just before the reset left web-probe absent for 3 minutes, 2026-12-13): make the kubelet hand it over now
		if needsPoke(f) && time.Since(poked) >= 20*time.Second {
			r.pokePrometheus(ctx)
			poked = time.Now()
		}
		if d := time.Since(tp); d > 2*time.Second {
			log.Printf("reset: the alert query took %s", d.Round(100*time.Millisecond))
		}
		if err != nil {
			log.Printf("reset: %v", err)
			cleanSince = time.Time{} // unknown is not clean
		} else if len(f) == 0 {
			if lastKey != "" {
				lastKey = ""
				log.Printf("reset: no alert firing or pending, %s after the quiet wait began", time.Since(start).Round(time.Second))
			}
			if cleanSince.IsZero() {
				cleanSince = time.Now()
			}
			if time.Since(cleanSince) >= confirm {
				// Kubernetes keeps events for an hour, also of deleted objects: the last scenario's (a Job's image pull
				// failures) and the reset's own must not be the next scenario's evidence
				te := time.Now()
				r.deleteEvents(ctx)
				log.Printf("reset: events deleted in %s", time.Since(te).Round(100*time.Millisecond))
				// the baseline (gen2knobs.go): the reset's commit and rollouts are not a recent change
				if err := r.commitBaseline(ctx); err != nil {
					return swept, fmt.Errorf("baseline commit: %w", err)
				}
				return swept, nil
			}
		} else {
			cleanSince, last = time.Time{}, f
			if key := strings.Join(f, ","); key != lastKey {
				lastKey = key
				log.Printf("reset: waiting for alerts (%s), %s after the quiet wait began", strings.Join(f, ", "), time.Since(start).Round(time.Second))
			}
			if !restarted && time.Since(start) > 4*time.Minute {
				restarted = true
				log.Printf("reset: alerts after %s (%s): restarting every workload once", time.Since(start).Round(time.Second), strings.Join(f, ", "))
				if _, err := r.kubectl(ctx, "-n", r.ns, "rollout", "restart", "deploy/web", "deploy/api", "deploy/worker", "deploy/postgres"); err != nil {
					log.Printf("reset: %v", err)
				}
				r.waitRollouts(ctx, 150*time.Second)
			}
		}
		time.Sleep(poll)
	}
	return swept, fmt.Errorf("baseline not quiet after 12m: %s", strings.Join(last, ", "))
}

// ---------------------------------------------------------------- remedy

func (r *runner) renderConfig(state string) (string, error) {
	tpl := r.config
	if tpl == "" {
		tpl = filepath.Join(r.zoo, "remedy.zoo.yaml")
	}
	b, err := os.ReadFile(tpl)
	if err != nil {
		return "", err
	}
	s := strings.NewReplacer("@W@", r.work, "@REPO@", r.repo, "@STATE@", state, "@PROM@", fmt.Sprint(r.promPort), "@NS@", r.ns, "@MODEL@", r.model, "@ADAPTER@", modelAdapter(), "@LANG@", r.language).Replace(string(b))
	if os.Getenv("ZOO_EVIDENCE") == "off" {
		if s, err = evidenceOff(s); err != nil {
			return "", err
		}
	}
	if s, err = aiKnobsApply(s, os.Getenv); err != nil {
		return "", err
	}
	if s, err = kubeObjectsOn(s, os.Getenv); err != nil {
		return "", err
	}
	if s, err = dbObserveOn(s, os.Getenv, r.ns); err != nil {
		return "", err
	}
	if s, err = externalActorsOn(s, os.Getenv); err != nil {
		return "", err
	}
	if s, err = observeRestricted(s, os.Getenv); err != nil {
		return "", err
	}
	if err = aiChallengeRemoved(os.Getenv); err != nil {
		return "", err
	}
	if s, err = vocabOn(s, os.Getenv); err != nil {
		return "", err
	}
	if s, err = domainOn(s, os.Getenv, r.repo); err != nil {
		return "", err
	}
	if s, err = gen1FixesOn(s, os.Getenv); err != nil {
		return "", err
	}
	if err = gen2FixesRemoved(os.Getenv); err != nil {
		return "", err
	}
	if s, err = noaiFixesOn(s, os.Getenv); err != nil {
		return "", err
	}
	if s, err = actionAllowOn(s, os.Getenv, os.ReadFile); err != nil {
		return "", err
	}
	if s, err = revertOnlyCauseOn(s, os.Getenv); err != nil { // after the allow-list: it joins its action_policy
		return "", err
	}
	if s, err = repairKnobsOn(s, os.Getenv); err != nil { // after it: they join the same action_policy
		return "", err
	}
	if s, err = coldStartOn(s, os.Getenv); err != nil { // coldstartknobs.go: after ZOO_REVERT_ONLY_CAUSE
		return "", err
	}
	if s, err = switchKnobsOn(s, os.Getenv); err != nil { // switchknobs.go
		return "", err
	}
	if s, err = fullPowerOn(s, os.Getenv, r.work, r.ns); err != nil { // fullpowerknobs.go
		return "", err
	}
	if s, err = knowledgeOn(s, os.Getenv); err != nil { // knowledgeknobs.go
		return "", err
	}
	if s, err = traceOn(s, os.Getenv, filepath.Clean(filepath.Join(state, ".."))); err != nil {
		return "", err
	}
	if s, err = arbitrationOn(s, os.Getenv); err != nil {
		return "", err
	}
	if sum := gen1EnvSummary(os.Getenv); sum != "" {
		log.Printf("conditions from the environment: %s", sum)
	}
	if sum := aiEnvSummary(os.Getenv); sum != "" {
		log.Printf("ai settings from the environment: %s", sum)
	}
	p := filepath.Join(state, "..", "remedy.yaml")
	return filepath.Clean(p), os.WriteFile(p, []byte(s), 0o644)
}

// once runs one remedy pass; the report, and stderr (slog JSON) appended to the scenario's log.
func (r *runner) once(ctx context.Context, cfg, logPath string) (server.Report, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	c := exec.CommandContext(ctx, filepath.Join(r.work, "bin", "remedy"), "once", "--config", cfg)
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
		return rep, runErr
	}
	return rep, nil
}

func incidents(ctx context.Context, dbPath string) ([]port.Incident, error) {
	if _, err := os.Stat(dbPath); err != nil {
		return nil, nil
	}
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		return nil, err
	}
	defer st.Close()
	return st.ListByState(ctx)
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return "…" + s[len(s)-n:]
}

// failing: the scenarios of an earlier run that were not fully right (wrong diagnosis or outcome, invalid,
// false positives of a control).
func failing(dir string) (map[string]bool, error) {
	b, err := os.ReadFile(filepath.Join(dir, "results.json"))
	if err != nil {
		return nil, err
	}
	var run Run
	if err := json.Unmarshal(b, &run); err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, res := range run.Results {
		if res.Invalid != "" || !res.DiagnosisCorrect || !res.OutcomeMatches || (!res.Control && !res.FixMatches) {
			out[res.ID] = true
		}
	}
	return out, nil
}

// parseDeadline: RFC3339, or HH:MM local — the next such time after now (a run started at 01:45 with 08:00 stops
// starting scenarios at 08:00 the same morning).
func parseDeadline(v string, now time.Time) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t, nil
	}
	hm, err := time.ParseInLocation("15:04", v, now.Location())
	if err != nil {
		return time.Time{}, fmt.Errorf("-deadline %q: RFC3339 or HH:MM", v)
	}
	t := time.Date(now.Year(), now.Month(), now.Day(), hm.Hour(), hm.Minute(), 0, 0, now.Location())
	if !t.After(now) {
		t = t.Add(24 * time.Hour)
	}
	return t, nil
}

// exclusiveLast keeps the order of the scenarios but moves the exclusive ones to the end. The lanes take scenarios
// from one queue; a lane that takes an exclusive scenario waits until every other lane is idle, so an exclusive
// scenario in the middle of the list idled a lane for as long as the other lane's scenario ran (a control observes
// for its whole timeout, up to 40 minutes). At the end the exclusive scenarios run one after the other anyway.
func exclusiveLast(pick []*Scenario) []*Scenario {
	out := make([]*Scenario, 0, len(pick))
	var excl []*Scenario
	for _, s := range pick {
		if s.Exclusive {
			excl = append(excl, s)
		} else {
			out = append(out, s)
		}
	}
	return append(out, excl...)
}

// startGate says, before each scenario, whether it must be skipped. A queue batch hands all its scenarios to one run
// and steers it with files (2026-12-09: before, a batch ran lanes-sized chunks and a lane idled until the slowest
// scenario of its chunk ended, a control up to 40 minutes): stopFile present = start no further scenario; holdFile
// present = wait (every poll) before the next one until it is gone or the stop file appears; a scenario not started
// (stop marker, or after stopAt) is logged and appended to unrunFile.
func startGate(stopAt time.Time, stopFile, unrunFile, holdFile string, poll time.Duration) func(*Scenario) bool {
	exists := func(f string) bool {
		if f == "" {
			return false
		}
		_, err := os.Stat(f)
		return err == nil
	}
	var mu sync.Mutex
	skip := func(s *Scenario, why string) bool {
		log.Printf("=== %s: skipped (%s)", s.ID, why)
		if unrunFile != "" {
			mu.Lock()
			if f, err := os.OpenFile(unrunFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
				fmt.Fprintln(f, s.ID)
				f.Close()
			}
			mu.Unlock()
		}
		return true
	}
	return func(s *Scenario) bool {
		for waited := false; exists(holdFile) && !exists(stopFile); waited = true {
			if !waited {
				log.Printf("hold file present: %s waits", s.ID)
			}
			time.Sleep(poll)
		}
		if exists(stopFile) {
			return skip(s, "stop marker")
		}
		if stopAt.IsZero() || time.Now().Before(stopAt) {
			return false
		}
		return skip(s, "deadline "+stopAt.Format("15:04"))
	}
}

// restartAll: no database session left; every workload but the volume ones restarted (fresh connection pools on the new
// database, no log lines of the last scenario); pods that read a Secret / ConfigMap before it was put back replaced.
func (r *runner) restartAll(ctx context.Context, vols []volumeWorkload, pt *phaseTimer) {
	r.terminateSessions(ctx)
	pt.mark("sessions")
	// every other workload restarts: fresh connection pools on the new database, no log lines of the last scenario
	isVol := map[string]bool{}
	for _, v := range vols {
		isVol[v.name] = true
	}
	restart := []string{"-n", r.ns, "rollout", "restart"}
	if out, err := r.outOnly(ctx, "", "kubectl", "-n", r.ns, "get", "deploy", "-o", "name"); err == nil {
		for _, d := range strings.Fields(out) {
			if !isVol[strings.TrimPrefix(d, "deployment.apps/")] {
				restart = append(restart, d)
			}
		}
	}
	if len(restart) > 4 {
		if _, err := r.kubectl(ctx, restart...); err != nil {
			log.Printf("reset: %v", err)
		}
	}
	pt.mark("restart")
	r.waitRollouts(ctx, 150*time.Second)
	pt.mark("wait2")
	// pods that read a Secret / ConfigMap at start and started before it was put back (stale.go)
	r.replaceStalePods(ctx)
	pt.mark("stale")
}

// freshCluster: zoo.sh rebuild resets a cluster it has just built (ZOO_RESET_FRESH=1): new database, new pods.
func freshCluster() bool { return os.Getenv("ZOO_RESET_FRESH") == "1" }

// quietTimes: how often the reset looks at the alerts, and how long the namespace must have been clean when it looks
// again. The confirmation has to span at least one evaluation of the alert rules (15 s in the zoo): it is what the old
// "two clean polls, 20 s apart" guaranteed, and 20 s / 20 s is the default. ZOO_RESET_QUIET_POLL=5s
// ZOO_RESET_QUIET_CONFIRM=15s polls more often (measured 2026-12-11, 10 resets each: 1.1 s faster on average: the wait is
// the time the alerts need to clear, not the polling grid).
func quietTimes() (poll, confirm time.Duration) {
	poll, confirm = 20*time.Second, 20*time.Second // 5 s / 15 s measured 1.1 s faster on average: not worth a changed default
	if d, err := time.ParseDuration(os.Getenv("ZOO_RESET_QUIET_POLL")); err == nil && d > 0 {
		poll = d
	}
	if d, err := time.ParseDuration(os.Getenv("ZOO_RESET_QUIET_CONFIRM")); err == nil && d > 0 {
		confirm = d
	}
	return poll, confirm
}

func envInt(k string, def int) int {
	if v := os.Getenv(k); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

// usableSpare: how many of the wanted spare lanes this cluster has (their namespaces exist); the run goes on with fewer
// and says so.
func (r *runner) usableSpare(workers, want int) int {
	have := 0
	for i := 0; i < workers+want && i < len(lanes); i++ {
		if i == 0 {
			have++
			continue
		}
		if _, err := r.kubectl(context.Background(), "get", "namespace", lanes[i].ns()); err != nil {
			break
		}
		have++
	}
	spare := have - workers
	if spare < 0 {
		spare = 0
	}
	if spare < want {
		log.Printf("spare lanes: %d wanted, %d usable (lanes %d..%d need `zoo.sh lanes`)", want, spare, workers+1, workers+want)
	}
	return spare
}

// runWithSpares: `workers` scenarios at once on workers+spare lanes (pool.go). Every lane the run used is reset (and
// stamped) when it ends.
func (r *runner) runWithSpares(ctx context.Context, feed *laneFeed, late func(*Scenario) bool, put func(*Scenario, Result), workers, spare int) (finish func()) {
	if !skipEnabled() {
		log.Printf("spare lanes: ZOO_RESET_SKIP is on for this run (a lane taken from the pool is checked, not reset again)")
		_ = os.Setenv("ZOO_RESET_SKIP", "on")
	}
	age := spareMaxAge()
	var pls []*poolLane
	for i := 0; i < workers+spare; i++ {
		lr := *r
		lr.lane, lr.ns, lr.pf, lr.prs, lr.dirty, lr.maxAge = lanes[i], lanes[i].ns(), nil, nil, true, age // unknown history: replace the pods
		pls = append(pls, &poolLane{r: &lr})
	}
	var excl sync.RWMutex // an exclusive scenario holds every lane: no other scenario, no reset
	pool := newLanePool(pls, spareResetters(), func(l *poolLane) error {
		excl.RLock()
		defer excl.RUnlock()
		return l.r.resetClean(ctx, "")
	})
	log.Printf("spare lanes: %d scenario(s) at once on %d lane(s), a lane taken from the pool may be up to %s old", workers, workers+spare, age)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for s := feed.next(); s != nil; s = feed.next() {
				if late(s) {
					continue
				}
				t0 := time.Now()
				l := pool.take()
				if w := time.Since(t0); w > 2*time.Second {
					log.Printf("%s: waited %s for a reset lane", s.ID, w.Round(time.Second))
				}
				if s.Exclusive {
					excl.Lock()
				} else {
					excl.RLock()
				}
				log.Printf("=== %s [%s]: %s", s.ID, l.r.ns, s.Title)
				res := l.r.scenario(ctx, s)
				res.Notes = append(res.Notes, "lane "+l.r.ns)
				if s.Exclusive {
					excl.Unlock()
				} else {
					excl.RUnlock()
				}
				put(s, res)
				pool.give(l)
			}
		}()
	}
	wg.Wait()
	// the caller records the fixtures (they read the baseline tag and the scenario's git steps, not the live repo, so the
	// resets that are already running do not matter), then calls finish
	return func() {
		pool.close()
		for _, l := range pls {
			l.r.stopPF()
		}
	}
}
