package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

//go:embed scripts/*.sh
var scripts embed.FS

func script(name string) string {
	b, err := scripts.ReadFile("scripts/" + name)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// Transport runs a shell script on a machine (on stdin: no quoting problems, nothing in a process list).
type Transport interface {
	Run(ctx context.Context, m *Machine, script string) (string, error)
}

type shellTransport struct{}

func (shellTransport) Run(ctx context.Context, m *Machine, script string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	var cmd *exec.Cmd
	if m.SSH == "" {
		cmd = exec.CommandContext(ctx, "bash", "-s")
	} else {
		cmd = exec.CommandContext(ctx, "ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=15", "-o", "ServerAliveInterval=30", m.SSH, m.Shell)
	}
	cmd.Stdin = strings.NewReader(machinePrelude(m) + script)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return redact(out.String()), fmt.Errorf("%s: %v: %s", m.Label, err, redact(strings.TrimSpace(errb.String())))
	}
	return out.String(), nil
}

// Stream runs script on the machine with its stdout copied into w (a TSDB pack: tens of MB, not held in memory);
// up to 20 minutes.
func (shellTransport) Stream(ctx context.Context, m *Machine, script string, w io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()
	var cmd *exec.Cmd
	if m.SSH == "" {
		cmd = exec.CommandContext(ctx, "bash", "-s")
	} else {
		cmd = exec.CommandContext(ctx, "ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=15", "-o", "ServerAliveInterval=30", m.SSH, m.Shell)
	}
	cmd.Stdin = strings.NewReader(machinePrelude(m) + script)
	var errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = w, &errb
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %v: %s", m.Label, err, redact(strings.TrimSpace(errb.String())))
	}
	return nil
}

func machinePrelude(m *Machine) string {
	p := ""
	if m.Prelude != "" {
		p = m.Prelude + "\n"
	}
	return p + script("common.sh")
}

var secretRE = regexp.MustCompile(`(sk-[A-Za-z0-9_-]{8,}|(?i:(api[_-]?key|token|secret)=)\S+)`)

// redact: nothing that looks like a key reaches the controller's log.
func redact(s string) string { return secretRE.ReplaceAllString(s, "<redacted>") }

func shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func exports(env map[string]string) string {
	var b strings.Builder
	for _, k := range sortedKeys(env) {
		fmt.Fprintf(&b, "export %s=%s\n", k, shq(env[k]))
	}
	return b.String()
}

var envKeyRE = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)

// Plan is what one batch runs.
type Plan struct {
	Job     Job
	Task    *Task
	Machine *Machine
	Cluster *Cluster
	Batch   string // directory name below <work>/queue
	IDs     []string
	Lanes   int
	SetDir  string // local dir shipped to the machine ("" = built-in set)
	// KnowledgeDir: the job's knowledge directory on the controller ("" = none), shipped to <work>/queue-knowledge/<job>
	KnowledgeDir string

	FeedIdleSec int // ZOO_FEED_IDLE_TIMEOUT of a feed batch (seconds)
}

// BatchEnv is the environment of the batch script. It carries no secret: the key stays in its file on the machine.
func (p Plan) BatchEnv() (map[string]string, error) {
	j := p.Job
	e := map[string]string{
		"ZQ_WORK": p.Cluster.WorkDir, "ZQ_REPO": p.Machine.Repo, "ZQ_PRELUDE": p.Machine.Prelude,
		"ZQ_IDS": strings.Join(p.IDs, " "), "ZQ_LANES": strconv.Itoa(p.Lanes), "ZQ_CHUNK": strconv.Itoa(p.Lanes),
		"ZQ_FEED_IDLE_S": strconv.Itoa(p.FeedIdleSec),
		"ZQ_REF":         j.Ref, "ZQ_WTDIR": p.Machine.WtDir, "ZQ_TAG": p.Cluster.GitopsTag, "ZQ_LEDGER_BASE": p.Cluster.LedgerBase, "ZQ_SET": j.Set,
	}
	if p.SetDir != "" {
		e["ZQ_SETDIR"] = p.Cluster.WorkDir + "/queue-sets/" + j.Set
	}
	if p.KnowledgeDir != "" {
		e["ZQ_KNOWLEDGEDIR"] = p.Cluster.WorkDir + "/queue-knowledge/" + batchSafe.ReplaceAllString(j.ID, "_")
	}
	var lines, keys []string
	for _, k := range sortedKeys(j.Env) {
		if !envKeyRE.MatchString(k) || strings.ContainsAny(j.Env[k], "\n\r") {
			return nil, fmt.Errorf("job env %q rejected", k)
		}
		lines = append(lines, k+"="+j.Env[k])
		keys = append(keys, k)
	}
	e["ZQ_ENV_LINES"], e["ZQ_ENV_KEYS"] = strings.Join(lines, "\n"), strings.Join(keys, "|")
	if j.Arm.None {
		e["ZQ_ARM"] = "none"
		e["ZQ_NOMODEL_CONFIG"] = p.Cluster.NoModelConfig
		return e, nil
	}
	key, ok := p.Machine.Keys[j.Arm.Key]
	if !ok {
		return nil, fmt.Errorf("machine %s has no key %q", p.Machine.Label, j.Arm.Key)
	}
	if key.Var == "" {
		key.Var = "OPENAI_API_KEY"
	}
	e["ZQ_ARM"], e["ZQ_BACKEND"], e["ZQ_URL"], e["ZQ_MODEL"] = "model", j.Arm.Backend, j.Arm.URL, j.Arm.Model
	e["ZQ_EFFORT"] = j.Arm.ReasoningEffort
	if j.Arm.MaxTokens > 0 {
		e["ZQ_MAXTOK"] = strconv.Itoa(j.Arm.MaxTokens)
	}
	e["ZQ_KEYFILE"], e["ZQ_KEYVAR"], e["ZQ_CHECK_OUTAGE"] = key.File, key.Var, "1"
	return e, nil
}

// LaunchScript writes the batch files on the machine and starts the batch detached (setsid where it exists, nohup on macOS).
func (p Plan) LaunchScript() (string, error) {
	env, err := p.BatchEnv()
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "set -u\nB=$(x %s)/queue/%s\nmkdir -p \"$B\" && rm -rf \"$B\"/* \n", shq(p.Cluster.WorkDir), p.Batch)
	b.WriteString("cat > \"$B/common.sh\" <<'ZQ_EOF_COMMON'\n" + script("common.sh") + "ZQ_EOF_COMMON\n")
	b.WriteString("cat > \"$B/env\" <<'ZQ_EOF_ENV'\n" + exports(env) + "ZQ_EOF_ENV\n")
	b.WriteString("cat > \"$B/run.sh\" <<'ZQ_EOF_RUN'\n" + script("batch.sh") + "ZQ_EOF_RUN\n")
	if p.SetDir != "" {
		tgz, err := tarGz(p.SetDir)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "S=$(x %s)/queue-sets/%s; rm -rf \"$S\"; mkdir -p \"$S\"\nbase64 -d <<'ZQ_EOF_SET' | tar -xz -C \"$S\"\n%s\nZQ_EOF_SET\n",
			shq(p.Cluster.WorkDir), p.Job.Set, tgz)
	}
	if p.KnowledgeDir != "" {
		tgz, err := tarGzKnowledge(p.KnowledgeDir)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "K=$(x %s)/queue-knowledge/%s; rm -rf \"$K\"; mkdir -p \"$K\"\nbase64 -d <<'ZQ_EOF_KNOW' | tar -xz -C \"$K\"\n%s\nZQ_EOF_KNOW\n",
			shq(p.Cluster.WorkDir), batchSafe.ReplaceAllString(p.Job.ID, "_"), tgz)
	}
	b.WriteString(`if command -v setsid >/dev/null 2>&1; then setsid -f bash "$B/run.sh" "$B" >/dev/null 2>&1 </dev/null; else nohup bash "$B/run.sh" "$B" >/dev/null 2>&1 </dev/null & fi
sleep 1; echo started
`)
	return b.String(), nil
}

// tarGz packs the *.yaml files of a directory, base64 (wrapped), for shipping inside a script; *.tsv files beside
// them (answer keys a knob reads from the set, e.g. ZOO_COLDSTART_KEY's merger-key.tsv) ship too.
// 2026-12-18: only *.yaml shipped, so cs2-careful / cs3-err10 (276 runs) all ended invalid on a missing merger-key.tsv.
func tarGz(dir string) (string, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil || len(files) == 0 {
		return "", fmt.Errorf("no *.yaml in %s", dir)
	}
	tsv, _ := filepath.Glob(filepath.Join(dir, "*.tsv"))
	files = append(files, tsv...)
	sort.Strings(files)
	names := make([]string, len(files))
	for i, f := range files {
		names[i] = filepath.Base(f)
	}
	return tarGzFiles(files, names)
}

// tarGzKnowledge packs a knowledge directory: rules/*.yaml (at least one) and overrides.yaml when present.
func tarGzKnowledge(dir string) (string, error) {
	files, err := filepath.Glob(filepath.Join(dir, "rules", "*.yaml"))
	if err != nil || len(files) == 0 {
		return "", fmt.Errorf("no rules/*.yaml in %s", dir)
	}
	sort.Strings(files)
	names := make([]string, len(files))
	for i, f := range files {
		names[i] = "rules/" + filepath.Base(f)
	}
	ov := filepath.Join(dir, "overrides.yaml")
	if _, err := os.Stat(ov); err == nil {
		files, names = append(files, ov), append(names, "overrides.yaml")
	}
	return tarGzFiles(files, names)
}

// tarGzFiles packs files under the given names, base64 (wrapped).
func tarGzFiles(files, names []string) (string, error) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for i, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			return "", err
		}
		if err := tw.WriteHeader(&tar.Header{Name: names[i], Mode: 0o644, Size: int64(len(data))}); err != nil {
			return "", err
		}
		if _, err := tw.Write(data); err != nil {
			return "", err
		}
	}
	if err := tw.Close(); err != nil {
		return "", err
	}
	if err := gz.Close(); err != nil {
		return "", err
	}
	s := base64.StdEncoding.EncodeToString(buf.Bytes())
	var w strings.Builder
	for len(s) > 76 {
		w.WriteString(s[:76] + "\n")
		s = s[76:]
	}
	w.WriteString(s)
	return w.String(), nil
}

// ProbeScript / CollectScript / StopScript: the small scripts with their environment.
func ProbeScript(cl *Cluster) string { return probeScript(cl, false) }

// probeScript: details = Config.ProbeDetails (ZQ_DETAILS=1: probe.sh also prints api_ok, leases, finished_pods).
func probeScript(cl *Cluster, details bool) string {
	env := map[string]string{"ZQ_WORK": cl.WorkDir, "ZQ_BUSY": cl.BusyCmd, "ZQ_HEALTH": cl.HealthCmd, "ZQ_HEALTH_WHY": cl.HealthWhy}
	if details {
		env["ZQ_DETAILS"] = "1"
	}
	return exports(env) + script("probe.sh")
}

func CollectScript(cl *Cluster, batch string) string {
	return exports(map[string]string{"ZQ_BATCH": cl.WorkDir + "/queue/" + batch}) + "ZQ_BATCH=$(x \"$ZQ_BATCH\")\n" + script("collect.sh")
}

func StopScript(cl *Cluster, batch string) string {
	return fmt.Sprintf("touch \"$(x %s)/queue/%s/stop\" && echo stopped\n", shq(cl.WorkDir), batch)
}

// Probe is the parsed output of probe.sh.
type Probe struct {
	Hold      bool
	FreeMB    int
	Load      float64
	LoadOK    bool // the probe reported a load it could parse
	Runners   int
	Locks     int
	OtherRun  int
	BusyCmd   bool
	Unhealthy bool
	Why       string // health_why output, one line
	Stray     string // pids of port-forwards that hold the zoo lock with nothing running (probe.sh stray_holders)
	BadRules  string // PrometheusRules no apply can update (probe.sh bad_rules)
	// Details: the probe ran with ZQ_DETAILS=1 and reported api_ok (Config.ProbeDetails). Leases / FinishedPods: -1 when
	// the probe did not report them (FinishedPods needs the API).
	Details      bool
	APIOK        bool
	Leases       int
	FinishedPods int
}

func ParseProbe(out string) (Probe, error) {
	p := Probe{Leases: -1, FinishedPods: -1}
	seen := 0
	for _, l := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(l), "=")
		if !ok {
			continue
		}
		n, _ := strconv.Atoi(v)
		switch k {
		case "hold":
			p.Hold, seen = v == "1", seen+1
		case "free_mb":
			p.FreeMB, seen = n, seen+1
		case "load":
			var err error
			p.Load, err = strconv.ParseFloat(v, 64)
			p.LoadOK = err == nil
		case "runners":
			p.Runners = n
		case "locks":
			p.Locks = n
		case "other_runner":
			p.OtherRun = n
		case "busy_cmd":
			p.BusyCmd = v == "1"
		case "unhealthy":
			p.Unhealthy = v == "1"
		case "why":
			p.Why = strings.TrimSpace(v)
		case "stray":
			p.Stray = strings.TrimSpace(v)
		case "bad_rules":
			p.BadRules = strings.TrimSpace(v)
		case "api_ok":
			p.Details, p.APIOK = true, v == "1"
		case "leases":
			if _, err := strconv.Atoi(v); err == nil {
				p.Leases = n
			}
		case "finished_pods":
			if _, err := strconv.Atoi(v); err == nil {
				p.FinishedPods = n
			}
		}
	}
	if seen < 2 {
		return p, fmt.Errorf("probe output not understood")
	}
	return p, nil
}

// Judge: is the cluster free to take, and why not. busyLocal is the result of the controller-side check.
func Judge(p Probe, g Guard, busyLocal bool) (free bool, reason string) {
	free, _, reason = judge(p, g, busyLocal)
	return free, reason
}

// Probe verdict classes (MachineState.State, the zoo_queue_cluster_state metric).
const (
	StFree        = "free"
	StBusy        = "busy"      // a zoo runner, a zoo lock holder or an external driver
	StHold        = "hold"      // the hold file is present
	StBlocked     = "blocked"   // a stray lock holder or a stale rule: a batch could not start
	StUnhealthy   = "unhealthy" // health_cmd failed
	StGuard       = "guard"     // memory or load guard
	StUnreachable = "unreachable"
)

// judge is Judge with the class of the verdict.
func judge(p Probe, g Guard, busyLocal bool) (free bool, state, reason string) {
	switch {
	case busyLocal:
		return false, StBusy, "busy (external driver, local check)"
	case p.BusyCmd:
		return false, StBusy, "busy (external driver)"
	case p.Runners > 0 || p.Locks > 0:
		return false, StBusy, "busy (zoo runner / lock active)"
	case p.Hold:
		return false, StHold, "hold file present"
	case p.Stray != "":
		return false, StBlocked, "a stray port-forward holds the zoo lock (pid " + p.Stray + "), a batch could not start"
	case p.BadRules != "":
		return false, StBlocked, "prometheusrule with a stale resourceVersion (" + p.BadRules + "), the rule sync would fail"
	case p.Unhealthy:
		if p.Why != "" {
			return false, StUnhealthy, "cluster unhealthy: " + p.Why
		}
		return false, StUnhealthy, "cluster unhealthy (health_cmd failed)"
	case g.MinFreeMemMB > 0 && p.FreeMB < g.MinFreeMemMB:
		return false, StGuard, fmt.Sprintf("memory guard (%d MB free < %d)", p.FreeMB, g.MinFreeMemMB)
	case g.MaxLoad > 0 && p.Load > g.MaxLoad:
		return false, StGuard, fmt.Sprintf("load guard (%.1f > %.1f)", p.Load, g.MaxLoad)
	}
	return true, StFree, "free"
}

// Collected is the parsed output of collect.sh.
type Collected struct {
	RC      string // "" = not finished
	Alive   bool
	Chunks  []ChunkInfo
	Outage  map[string]int
	Unrun   map[string]bool
	Meta    string
	LogTail string
	Results []runResult

	// a feed batch (lane-level pull, 2026-12-09): the runner's idle lanes wait for ids appended to $B/feed
	Feed    bool
	Fed     int  // non-empty lines in the feed (ids and END)
	FeedEnd bool // END written
	Idle    int  // lanes waiting (runner's idle file)
	Lanes   int
	Taken   int        // feed lines the runner has consumed
	Holds   []holdSpan // when the hold file was present (feed batches flag scenarios that overlap it)
}

type holdSpan struct{ From, To time.Time } // To zero = still on

// Unconsumed: lines in the feed the runner has not read yet.
func (c Collected) Unconsumed() int { return max(c.Fed-c.Taken, 0) }

type ChunkInfo struct {
	Name string
	RC   int
	Hold bool
	IDs  []string
}

type runResult struct {
	ID          string    `json:"id"`
	Started     time.Time `json:"started"`
	Invalid     string    `json:"invalid"`
	DurationSec float64   `json:"duration_s"`
	Incidents   []struct {
		Model     string `json:"model"`
		TokensIn  int    `json:"tokens_in"`
		TokensOut int    `json:"tokens_out"`
		AICalls   int    `json:"ai_calls"`
	} `json:"incidents"`
}

func ParseCollect(out string) (Collected, error) {
	c := Collected{Outage: map[string]int{}, Unrun: map[string]bool{}}
	sec, body := "", []string{}
	flush := func() error {
		text := strings.Join(body, "\n")
		switch sec {
		case "STATUS":
			for _, l := range body {
				k, v, _ := strings.Cut(l, "=")
				switch k {
				case "rc":
					c.RC = strings.TrimSpace(v)
				case "alive":
					c.Alive = v == "1"
				case "feed":
					c.Feed = v == "1"
				case "feed_end":
					c.FeedEnd = v == "1"
				case "fed":
					c.Fed, _ = strconv.Atoi(strings.TrimSpace(v))
				case "idle":
					c.Idle, _ = strconv.Atoi(strings.TrimSpace(v))
				case "lanes":
					c.Lanes, _ = strconv.Atoi(strings.TrimSpace(v))
				case "taken":
					c.Taken, _ = strconv.Atoi(strings.TrimSpace(v))
				}
			}
		case "META":
			c.Meta = strings.TrimSpace(text)
		case "LOG":
			c.LogTail = strings.TrimSpace(text)
		case "CHUNKS":
			for _, l := range body {
				f := strings.Fields(l)
				if len(f) < 4 {
					continue
				}
				ci := ChunkInfo{Name: f[0]}
				ci.RC, _ = strconv.Atoi(strings.TrimPrefix(f[1], "rc="))
				ci.Hold = f[2] == "hold=1"
				ci.IDs = strings.Split(strings.TrimPrefix(f[3], "ids="), ",")
				c.Chunks = append(c.Chunks, ci)
			}
		case "OUTAGE":
			for _, l := range body {
				f := strings.Fields(l)
				if len(f) == 2 {
					n, _ := strconv.Atoi(f[1])
					c.Outage[f[0]] += n
				}
			}
		case "UNRUN":
			for _, l := range body {
				if s := strings.TrimSpace(l); s != "" {
					c.Unrun[s] = true
				}
			}
		case "HOLDS":
			for _, l := range body {
				f := strings.Fields(l)
				if len(f) != 2 {
					continue
				}
				n, err := strconv.ParseInt(f[1], 10, 64)
				if err != nil {
					continue
				}
				at := time.Unix(n, 0)
				switch {
				case f[0] == "on":
					c.Holds = append(c.Holds, holdSpan{From: at})
				case f[0] == "off" && len(c.Holds) > 0 && c.Holds[len(c.Holds)-1].To.IsZero():
					c.Holds[len(c.Holds)-1].To = at
				}
			}
		case "RESULTS":
			var f struct {
				Results []runResult `json:"results"`
			}
			if err := json.Unmarshal([]byte(text), &f); err != nil {
				return fmt.Errorf("results.json: %w", err)
			}
			c.Results = append(c.Results, f.Results...)
		}
		body = body[:0]
		return nil
	}
	ended := false
	for _, l := range strings.Split(out, "\n") {
		if m, ok := strings.CutPrefix(l, "@@"); ok {
			if err := flush(); err != nil {
				return c, err
			}
			sec = strings.TrimSpace(m)
			if sec == "END" {
				ended = true
			}
			continue
		}
		body = append(body, l)
	}
	if !ended {
		return c, fmt.Errorf("collect output cut short")
	}
	return c, nil
}

// AttemptResults maps a batch's output to per-scenario results for the ids the batch was asked to run.
func (c Collected) AttemptResults(ids []string) map[string]AttemptResult {
	hold := map[string]bool{}
	for _, ch := range c.Chunks {
		for _, id := range ch.IDs {
			hold[id] = hold[id] || ch.Hold
		}
	}
	out := map[string]AttemptResult{}
	for _, id := range ids {
		out[id] = AttemptResult{Unrun: c.Unrun[id], Outage: c.Outage[id], Hold: hold[id]}
	}
	for _, r := range c.Results {
		a, ok := out[r.ID]
		if !ok {
			continue
		}
		a.Present, a.Invalid, a.Started, a.DurSec = true, r.Invalid, r.Started, r.DurationSec
		if c.Feed && c.held(r.Started, r.DurationSec) {
			a.Hold = true // a feed batch is one long chunk: only the scenarios that overlap the hold file count
		}
		for _, in := range r.Incidents {
			a.TokensIn += in.TokensIn
			a.TokensOut += in.TokensOut
			a.Calls += in.AICalls
			if in.Model != "" {
				a.Model = in.Model
			}
		}
		out[r.ID] = a
	}
	return out
}

// held: the hold file was present at some time during [start, start+dur] (the batch looks every 10 s).
func (c Collected) held(start time.Time, dur float64) bool {
	end := start.Add(time.Duration(dur * float64(time.Second)))
	for _, h := range c.Holds {
		if h.From.After(end) {
			continue
		}
		if h.To.IsZero() || !h.To.Before(start) {
			return true
		}
	}
	return false
}

// FeedScript appends lines (scenario ids, or END) to a batch's feed file; the runner takes complete lines only.
func FeedScript(cl *Cluster, batch string, lines []string) string {
	return fmt.Sprintf("F=\"$(x %s)/queue/%s/feed\"; [ -f \"$F\" ] || exit 3\nprintf '%%s\\n' %s >> \"$F\" && echo fed\n",
		shq(cl.WorkDir), batch, strings.Join(quoteAll(lines), " "))
}

func quoteAll(ss []string) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = shq(s)
	}
	return out
}

// ArchiveScript prints the small result files of a batch as base64 tar.gz: everything except the bulky parts (the
// remedy database, the regression fixtures, TSDB copies and packs). state/ai-runs stays: what the model was
// shown and asked, turn by turn, is what a diagnosis is analysed from (2026-12-11: a controller that dropped the whole
// state dir left the evidence of 89 runs on the machines). The replay fixtures stay too (2026-12-17: tens of KB per
// scenario, and without them a run cannot be replayed away from its machine); their TSDB pack (*.tsdb.tar.*, tens of
// MB) comes separately, streamed (PackListScript).
func ArchiveScript(cl *Cluster, batch string) string {
	return exports(map[string]string{"ZQ_BATCH": cl.WorkDir + "/queue/" + batch}) + `B=$(x "$ZQ_BATCH")
cd "$B" || exit 1
echo "@@ARCHIVE"
tar -czf - --exclude=regression --exclude='*.db' --exclude='*.db-*' --exclude='*.tsdb.tar.*' --exclude='*.tsdb' --exclude=tsdb . 2>/dev/null | base64
echo "@@END"
`
}

// ExtractArchive unpacks the output of ArchiveScript into dir.
func ExtractArchive(out, dir string) error {
	_, body, ok := strings.Cut(out, "@@ARCHIVE\n")
	if !ok {
		return fmt.Errorf("no archive in output")
	}
	body, _, _ = strings.Cut(body, "@@END")
	raw, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(body), ""))
	if err != nil {
		return err
	}
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := filepath.Clean(h.Name)
		if filepath.IsAbs(name) || name == ".." || strings.HasPrefix(name, ".."+string(filepath.Separator)) {
			continue
		}
		dst := filepath.Join(dir, name)
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(dst, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return err
			}
			f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
			if err != nil {
				return err
			}
			if _, err := io.Copy(f, tr); err != nil { //nolint:gosec // our own batch output, size bounded by the tar
				f.Close()
				return err
			}
			f.Close()
		}
	}
}
