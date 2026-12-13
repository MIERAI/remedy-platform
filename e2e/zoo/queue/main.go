// zoo-queue: a job queue for the fault zoo. It keeps every machine / cluster of a private config busy with the jobs of a
// private jobs file (scenario set x model arm x repeats), starts only on idle clusters, keeps the cheap token-heavy jobs
// for the night window, reruns invalid scenarios on the same cluster and accounts tokens, time and window per scenario.
// See README.md in e2e/zoo (the queue section).
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"
)

const usage = `usage: zoo-queue [-config FILE] <command>
  start [-foreground]   run the controller (detached unless -foreground)
  stop [-no-wait]       stop dispatching; running batches end at their next scenario chunk, clusters are left clean;
                        the controller exits when they ended (-no-wait: at once, a later start picks them up again)
  status [-json]        what runs where, the queue, ETA
  add FILE              append the jobs of FILE (a jobs file) to the jobs file; running controllers pick them up
  report [-json]        totals per job, per model, per window, per machine
  plan JOB              the scenario shares of a job (the split rule), without running anything
  check                 validate the config and the jobs file
  probe                 read-only look at every cluster: would the queue take it, and if not why not
  cancel JOB            kill the job's running batches and never start it again (reruns included)
  experiment list|plan ID|report ID [-json]
                        the experiments of the jobs file (a comparison between arms, written once): list them, show
                        the jobs one expands into, or the per-arm result and the verdict against its judge
  archive JOB           fetch the archive of the job's finished batches again from their machines (after the archive script
                        was changed, or a machine was off at the time); the controller need not run
  reset CLUSTER|all     reset a cluster (machine/cluster) or every cluster that runs no queue task to the baseline, detached
                        on its machine (zoo.sh start); -force also resets one the queue is running a task on
config: -config, or $ZOO_QUEUE_CONFIG`

func main() {
	fs := flag.NewFlagSet("zoo-queue", flag.ExitOnError)
	cfgPath := fs.String("config", os.Getenv("ZOO_QUEUE_CONFIG"), "queue config file (private)")
	fs.Usage = func() { fmt.Fprintln(os.Stderr, usage) }
	_ = fs.Parse(os.Args[1:])
	args := fs.Args()
	if len(args) == 0 || *cfgPath == "" {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	cfg, err := LoadConfig(*cfgPath)
	if err != nil {
		fatal(err)
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "start":
		cmdStart(cfg, *cfgPath, rest)
	case "run": // internal: the controller itself
		cmdRun(cfg, *cfgPath)
	case "stop":
		cmdStop(cfg, rest)
	case "status":
		cmdStatus(cfg, rest)
	case "add":
		cmdAdd(cfg, rest)
	case "report":
		cmdReport(cfg, rest)
	case "plan":
		cmdPlan(cfg, rest)
	case "check":
		cmdCheck(cfg)
	case "probe":
		cmdProbe(cfg)
	case "cancel":
		if len(rest) != 1 {
			fatal(fmt.Errorf("cancel JOB"))
		}
		if err := RequestCancel(cfg.StateDir, rest[0]); err != nil {
			fatal(err)
		}
		fmt.Printf("cancel requested for %s: the controller kills its running batches and starts nothing of it again\n", rest[0])
	case "reset":
		cmdReset(cfg, rest)
	case "experiment":
		cmdExperiment(cfg, rest)
	case "archive":
		cmdArchive(cfg, rest)
	default:
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
}

// cmdReset starts the reset of one cluster or all, on their machines, and says where each reset logs. A cluster the
// queue runs a task on is left alone unless -force.
func cmdReset(cfg *Config, args []string) {
	force := false
	var target string
	for _, a := range args {
		if a == "-force" {
			force = true
		} else {
			target = a
		}
	}
	if target == "" {
		fatal(fmt.Errorf("reset CLUSTER|all (machine/cluster), optional -force"))
	}
	ts, err := cfg.ResetTargets(target)
	if err != nil {
		fatal(err)
	}
	st, err := LoadState(cfg.StateDir)
	if err != nil {
		fatal(err)
	}
	busy := map[string]string{}
	for _, js := range st.Jobs {
		for _, t := range js.Tasks {
			if t.Status == TaskRunning {
				busy[clusterKey(t.Machine, t.Cluster)] = t.ID
			}
		}
	}
	tr := shellTransport{}
	for _, x := range ts {
		key := clusterKey(x.M.Label, x.Cl.Name)
		if id, ok := busy[key]; ok && !force {
			fmt.Printf("%s: skipped, the queue runs %s on it (-force resets it anyway)\n", key, id)
			continue
		}
		out, err := tr.Run(context.Background(), x.M, ResetScript(x.M, x.Cl, cfg.Reset))
		if err != nil {
			fmt.Printf("%s: could not start: %v\n", key, err)
			continue
		}
		fmt.Printf("%s: %s", key, out)
		if err := noteManualReset(cfg.StateDir, key, time.Now()); err != nil { // the controller follows it (metrics)
			fmt.Printf("%s: note for the controller not written: %v\n", key, err)
		}
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "zoo-queue:", err)
	os.Exit(1)
}

func pidFile(cfg *Config) string { return filepath.Join(cfg.StateDir, "controller.pid") }

// lockController takes the single-instance lock (flock on the pid file); the lock dies with the process.
func lockController(cfg *Config) (*os.File, error) {
	if err := os.MkdirAll(cfg.StateDir, 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(pidFile(cfg), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("another controller is running")
	}
	_ = f.Truncate(0)
	_, _ = f.WriteString(strconv.Itoa(os.Getpid()))
	return f, nil
}

func controllerAlive(cfg *Config) bool {
	f, err := os.OpenFile(pidFile(cfg), os.O_RDWR, 0o644)
	if err != nil {
		return false
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return true
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
}

func cmdStart(cfg *Config, cfgPath string, args []string) {
	if len(args) > 0 && args[0] == "-foreground" {
		cmdRun(cfg, cfgPath)
		return
	}
	if controllerAlive(cfg) {
		fatal(fmt.Errorf("a controller is already running"))
	}
	_ = os.Remove(filepath.Join(cfg.StateDir, "STOP"))
	_ = os.Remove(filepath.Join(cfg.StateDir, "STOP-NOWAIT"))
	logf, err := os.OpenFile(filepath.Join(cfg.StateDir, "queue.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		if mkerr := os.MkdirAll(cfg.StateDir, 0o755); mkerr != nil {
			fatal(mkerr)
		}
		if logf, err = os.OpenFile(filepath.Join(cfg.StateDir, "queue.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err != nil {
			fatal(err)
		}
	}
	self, _ := os.Executable()
	c := exec.Command(self, "-config", cfgPath, "run")
	c.Stdout, c.Stderr = logf, logf
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := c.Start(); err != nil {
		fatal(err)
	}
	fmt.Printf("controller started (pid %d), log %s\n", c.Process.Pid, logf.Name())
}

func cmdRun(cfg *Config, cfgPath string) {
	lock, err := lockController(cfg)
	if err != nil {
		fatal(err)
	}
	defer lock.Close()
	logf := func(format string, a ...any) {
		fmt.Printf("%s %s\n", time.Now().Format("2006-01-02 15:04:05"), redact(fmt.Sprintf(format, a...)))
	}
	e, err := NewEngine(cfg, shellTransport{}, logf)
	if err != nil {
		fatal(err)
	}
	e.watchConfig(cfgPath)
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	e.publish()
	stopMetrics, err := serveMetrics(cfg.Metrics, e.met)
	if err != nil {
		fatal(fmt.Errorf("metrics: %w", err))
	}
	if stopMetrics != nil {
		defer stopMetrics()
		logf("metrics: GET /metrics on %s", cfg.Metrics)
	}
	logf("controller up: %d machine(s), poll %ds, night %s-%s %s", len(cfg.Machines), cfg.PollSeconds, cfg.Night.Start, cfg.Night.End, cfg.Night.TZ)
	wk := newWaker(cfg.JobsFile, cfg.StateDir)
	for {
		wk.mark() // before the tick: a change made while it runs wakes the next wait at once
		done, err := e.Tick(ctx)
		if err != nil {
			logf("tick: %v", err)
		}
		if done {
			break
		}
		if !e.sleepUntilNextTick(ctx, wk) {
			// a signal never kills running batches: they are detached and end at their chunk boundary; a restart adopts them
			logf("signal: leaving; running batches continue and are adopted by the next start")
			_ = e.st.Save(cfg.StateDir)
			return
		}
	}
	_ = os.Remove(filepath.Join(cfg.StateDir, "STOP"))
	_ = os.Remove(filepath.Join(cfg.StateDir, "STOP-NOWAIT"))
	logf("controller stopped")
}

func cmdStop(cfg *Config, args []string) {
	name := "STOP"
	if len(args) > 0 && args[0] == "-no-wait" {
		name = "STOP-NOWAIT"
	}
	if err := os.MkdirAll(cfg.StateDir, 0o755); err != nil {
		fatal(err)
	}
	if !controllerAlive(cfg) {
		fmt.Println("no controller running; nothing to stop (batches that are still running end at their own pace)")
		return
	}
	if err := os.WriteFile(filepath.Join(cfg.StateDir, name), nil, 0o644); err != nil {
		fatal(err)
	}
	fmt.Println("stop requested: no new batches; running ones end after their current chunk. `status` shows when the controller is gone.")
}

func cmdStatus(cfg *Config, args []string) {
	st, err := LoadState(cfg.StateDir)
	if err != nil {
		fatal(err)
	}
	if len(args) > 0 && args[0] == "-json" {
		out := map[string]any{"controller": controllerAlive(cfg), "state": st}
		writeJSON(os.Stdout, out)
		return
	}
	WriteStatus(os.Stdout, cfg, st, controllerAlive(cfg), time.Now())
}

func writeJSON(w io.Writer, v any) {
	b, _ := yamlJSON(v)
	fmt.Fprintln(w, b)
}

func cmdReport(cfg *Config, args []string) {
	st, err := LoadState(cfg.StateDir)
	if err != nil {
		fatal(err)
	}
	r := BuildReport(st)
	if len(args) > 0 && args[0] == "-json" {
		if err := r.JSON(os.Stdout); err != nil {
			fatal(err)
		}
		return
	}
	r.Write(os.Stdout)
}

func cmdAdd(cfg *Config, args []string) {
	if len(args) != 1 {
		fatal(fmt.Errorf("add FILE"))
	}
	add, err := LoadJobs(args[0])
	if err != nil {
		fatal(err)
	}
	have, err := LoadJobs(cfg.JobsFile)
	if err != nil {
		fatal(err)
	}
	ids := map[string]bool{}
	for _, j := range have {
		ids[j.ID] = true
	}
	led, _ := LoadLedger(cfg.StateDir)
	for _, j := range add {
		if ids[j.ID] {
			fatal(fmt.Errorf("job %s already exists", j.ID))
		}
		if err := cfg.CheckJob(j, led); err != nil {
			fatal(fmt.Errorf("job %s: %w", j.ID, err))
		}
	}
	all := append(have, add...)
	b, err := yaml.Marshal(JobsFile{Jobs: all})
	if err != nil {
		fatal(err)
	}
	tmp := cfg.JobsFile + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		fatal(err)
	}
	if err := os.Rename(tmp, cfg.JobsFile); err != nil {
		fatal(err)
	}
	fmt.Printf("added %d job(s) to %s\n", len(add), cfg.JobsFile)
}

func cmdPlan(cfg *Config, args []string) {
	if len(args) != 1 {
		fatal(fmt.Errorf("plan JOB"))
	}
	jobs, err := LoadJobs(cfg.JobsFile)
	if err != nil {
		fatal(err)
	}
	for _, j := range jobs {
		if j.ID != args[0] {
			continue
		}
		items, err := LoadScenarios(cfg.SetSrc(j.Set))
		if err != nil {
			fatal(err)
		}
		if j.ShardsAuto {
			j.Shards = cfg.autoShards(j) // as the controller plans it (state.go Sync)
		}
		for _, t := range PlanTasks(j, items) {
			fmt.Printf("%s: %s\n", t.ID, strings.Join(t.Order, " "))
		}
		return
	}
	fatal(fmt.Errorf("no job %s", args[0]))
}

func cmdCheck(cfg *Config) {
	jobs, err := LoadJobs(cfg.JobsFile)
	if err != nil {
		fatal(err)
	}
	led, err := LoadLedger(cfg.StateDir)
	if err != nil {
		fatal(err)
	}
	bad := 0
	for _, j := range jobs {
		if err := cfg.CheckJob(j, led); err != nil {
			fmt.Printf("job %s: REFUSED: %v\n", j.ID, err)
			bad++
			continue
		}
		fmt.Printf("job %s: ok (set %s, arm %s, repeat %d, window %s)\n", j.ID, j.Set, j.Arm.Label(), j.Repeat, j.Window)
	}
	fmt.Printf("%d machine(s), %d job(s), %d refused\n", len(cfg.Machines), len(jobs), bad)
}

// cmdProbe is read only: it runs the same probe the controller runs and prints the verdict. Nothing is started.
func cmdProbe(cfg *Config) {
	e, err := NewEngine(cfg, shellTransport{}, func(string, ...any) {})
	if err != nil {
		fatal(err)
	}
	for i := range cfg.Machines {
		m := &cfg.Machines[i]
		for j := range m.Clusters {
			cl := &m.Clusters[j]
			out, err := e.tr.Run(context.Background(), m, ProbeScript(cl))
			var p Probe
			if err == nil {
				p, err = ParseProbe(out)
			}
			if err != nil {
				fmt.Printf("%s/%s: unreachable: %s\n", m.Label, cl.Name, firstLine(err.Error()))
				continue
			}
			busyLocal := cl.BusyLocal != "" && e.busy(cl.BusyLocal)
			free, why := Judge(p, m.Guard, busyLocal)
			fmt.Printf("%s/%s: free=%v (%s) free_mb=%d load=%.1f runners=%d locks=%d hold=%v busy_cmd=%v busy_local=%v\n", m.Label, cl.Name, free, why,
				p.FreeMB, p.Load, p.Runners, p.Locks, p.Hold, p.BusyCmd, busyLocal)
		}
	}
}

// cmdExperiment: list | plan ID | report ID [-json].
func cmdExperiment(cfg *Config, args []string) {
	if len(args) == 0 {
		fatal(fmt.Errorf("experiment list | plan ID | report ID [-json]"))
	}
	exps, err := LoadExperiments(cfg.JobsFile)
	if err != nil {
		fatal(err)
	}
	find := func(id string) *Experiment {
		for i := range exps {
			if exps[i].ID == id {
				return &exps[i]
			}
		}
		fatal(fmt.Errorf("no experiment %q in %s", id, cfg.JobsFile))
		return nil
	}
	switch args[0] {
	case "list":
		for i := range exps {
			e := &exps[i]
			fmt.Printf("%s: set %s, %d scenario(s), arms %s, %d repeat(s), %s\n", e.ID, e.Set, len(e.IDs), armNames(e), e.reps(), e.Validate2())
		}
	case "plan":
		if len(args) < 2 {
			fatal(fmt.Errorf("experiment plan ID"))
		}
		e := find(args[1])
		jobs, err := e.Expand()
		if err != nil {
			fatal(err)
		}
		fmt.Printf("%s: %d job(s), %d scenario(s) x %d arm(s) x %d repeat(s)\n", e.ID, len(jobs), len(e.IDs), len(e.Arms), e.reps())
		for _, j := range jobs {
			fmt.Printf("  %-34s arm %-8s ref %s env %v clusters %v\n", j.ID, j.Exp.Arm, short(j.Ref), j.Env, j.Clusters)
		}
	case "report":
		if len(args) < 2 {
			fatal(fmt.Errorf("experiment report ID [-json]"))
		}
		e := find(args[1])
		if err := e.Validate(); err != nil {
			fatal(err)
		}
		st, err := LoadState(cfg.StateDir)
		if err != nil {
			fatal(err)
		}
		runs, batches, open := collectExperiment(cfg.StateDir, st, e)
		rep := BuildExpReport(e, runs, batches, open)
		if len(args) > 2 && args[2] == "-json" {
			b, _ := json.MarshalIndent(rep, "", " ")
			fmt.Println(string(b))
			return
		}
		fmt.Print(rep.Text())
	default:
		fatal(fmt.Errorf("experiment list | plan ID | report ID [-json]"))
	}
}

func armNames(e *Experiment) string {
	var n []string
	for _, a := range e.Arms {
		n = append(n, a.Name)
	}
	return strings.Join(n, ",")
}

// Validate2: "ok" or what is wrong (the one line of `experiment list`).
func (e *Experiment) Validate2() string {
	if err := e.Validate(); err != nil {
		return "INVALID: " + err.Error()
	}
	return "ok"
}

// cmdArchive: archive JOB, again. Reads the state, asks every machine for the batches of the finished tasks.
func cmdArchive(cfg *Config, args []string) {
	if len(args) != 1 {
		fatal(fmt.Errorf("archive JOB"))
	}
	st, err := LoadState(cfg.StateDir)
	if err != nil {
		fatal(err)
	}
	e, err := NewEngine(cfg, shellTransport{}, func(f string, a ...any) { fmt.Fprintf(os.Stderr, f+"\n", a...) })
	if err != nil {
		fatal(err)
	}
	e.st = st
	done, failed, err := e.Rearchive(context.Background(), args[0])
	if err != nil {
		fatal(err)
	}
	fmt.Printf("%s: %d batch(es) archived again, %d failed\n", args[0], done, failed)
}
