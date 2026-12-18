// Package live: the change ops that act on the running system directly, for objects and states no repository holds —
// a pod to recreate, a command to run in a container (SQL through psql, sysctl, prlimit, a signal), an object to delete
// or patch (any kind, cluster-scoped included). They exist for one configuration only: an instance whose data class is
// synthetic, where the platform's AI has the same permissions as a human operator (user decision 2026-12-17; design
// §6.42). The server refuses the switches that use them for any other data class.
//
// What stays, whatever the switches: every command and its result goes to the audit log first (Audit; an executor
// without a writable audit log refuses to run anything), and what the op did is verified afterwards like any fix
// (symptom, workload health, regression watch; the cause check when the change names one).
//
// The ops are a port.Fixer for the plugin name "live" (Fixer wraps the plugin client for every other plugin). Their
// fields are scalars:
//
//	restart     kind (Deployment | StatefulSet | DaemonSet | Pod), name, namespace — rollout restart, or delete the pod
//	            when a controller owns it (a bare pod is refused: nothing would recreate it)
//	exec        kind (Pod or a workload kind: kubectl exec picks a pod), name, namespace, container (optional),
//	            command (one shell command line, run with sh -c in the container)
//	k8s-delete  kind (any resource kubectl knows, e.g. cronjob, mutatingwebhookconfiguration), name, namespace ("" for
//	            a cluster-scoped kind)
//	k8s-patch   kind, name, namespace, patch_type (merge | json | strategic; default merge), patch (JSON)
//	free        the free repair session (free.go): the model runs commands in a sandboxed shell; fields carry the
//	            conclusion it starts from
//
// Fields check_source / check_query / check_expect (optional, every op) are the change's own cause check; the
// proposer turns them into the proposal's verify.cause (they are not read here).
package live

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// Plugin: the plugin name of the live ops (FixSpec.Plugin, "live/<op>" in allow-lists and outcomes).
const Plugin = "live"

// The ops.
const (
	OpRestart = "restart"
	OpExec    = "exec"
	OpDelete  = "k8s-delete"
	OpPatch   = "k8s-patch"
	OpFree    = "free"
)

// Fields read by the proposer, not the executor: the change's own cause check (verify.cause).
const (
	FieldCheckSource = "check_source"
	FieldCheckQuery  = "check_query"
	FieldCheckExpect = "check_expect"
)

// Ops: every op of the plugin.
func Ops() []string { return []string{OpRestart, OpExec, OpDelete, OpPatch, OpFree} }

// StructuredOps: the ops a diagnosis names one at a time (free is a session, not one change).
func StructuredOps() []string { return []string{OpRestart, OpExec, OpDelete, OpPatch} }

// IsOp: op is an op of the plugin.
func IsOp(op string) bool {
	for _, o := range Ops() {
		if o == op {
			return true
		}
	}
	return false
}

const (
	defaultTimeout = 60 * time.Second
	maxShown       = 4000  // output in a summary / shown to the model
	maxRecorded    = 16000 // output in the audit log
)

// Runner runs one argv (exec in production, a fake in tests): combined output, exit code (-1 = did not run).
type Runner interface {
	Run(ctx context.Context, argv, env []string, dir string) (out string, exit int, err error)
}

// Exec: the production runner.
type Exec struct{}

// Run implements Runner.
func (Exec) Run(ctx context.Context, argv, env []string, dir string) (string, int, error) {
	if len(argv) == 0 {
		return "", -1, errors.New("live: empty command")
	}
	var b bytes.Buffer
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stdout, cmd.Stderr, cmd.Dir = &b, &b, dir
	if env != nil {
		cmd.Env = env
	}
	err := cmd.Run()
	var ee *exec.ExitError
	switch {
	case err == nil:
		return b.String(), 0, nil
	case errors.As(err, &ee):
		return b.String(), ee.ExitCode(), nil
	}
	return b.String(), -1, err
}

// Record: one line of the audit log.
type Record struct {
	At         time.Time `json:"at"`
	Proposal   string    `json:"proposal,omitempty"`
	Session    string    `json:"session,omitempty"` // the free repair session
	Op         string    `json:"op"`                // live/<op>, or the evidence source
	Phase      string    `json:"phase"`             // intent | result | end (a free session's last line)
	Command    string    `json:"command"`           // what runs, as one line
	Exit       *int      `json:"exit,omitempty"`
	Output     string    `json:"output,omitempty"` // secrets redacted, cut
	DurationMS int64     `json:"duration_ms,omitempty"`
	Error      string    `json:"error,omitempty"`
	// Contaminated: the command reached outside its own lane (free.go's detection; the run is excluded from scoring).
	Contaminated []string `json:"contaminated,omitempty"`
	// Turns / Ended (phase end): the model calls of the free session and how it ended (Result.Ended).
	Turns int    `json:"turns,omitempty"`
	Ended string `json:"ended,omitempty"`
}

// Audit: the append-only audit log (JSON lines). Every write is synced; a failed write stops the op.
type Audit struct {
	Path string
	// Redact hides secret values in commands and outputs (the server sets regress.RedactText; not imported here:
	// regress depends on the gitops fixer). nil = written as they are.
	Redact func(string) string
	mu     sync.Mutex
}

func (a *Audit) redact(s string) string {
	if a == nil || a.Redact == nil {
		return s
	}
	return a.Redact(s)
}

// Write appends one record (secrets in Command and Output are redacted; Output is cut).
func (a *Audit) Write(r Record) error {
	if a == nil || a.Path == "" {
		return errors.New("live: no audit log configured: nothing runs without one")
	}
	r.Command = a.redact(r.Command)
	r.Output = cut(a.redact(r.Output), maxRecorded)
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(a.Path), 0o755); err != nil {
		return fmt.Errorf("live: audit log: %w", err)
	}
	f, err := os.OpenFile(a.Path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("live: audit log: %w", err)
	}
	defer f.Close()
	if _, err := f.Write(append(b, '\n')); err != nil {
		return fmt.Errorf("live: audit log: %w", err)
	}
	return f.Sync()
}

// Executor runs the structured ops with kubectl.
type Executor struct {
	Kubectl    string // default kubectl
	Kubeconfig string // required
	Timeout    time.Duration
	Audit      *Audit
	R          Runner
	Now        func() time.Time
}

func (e *Executor) now() time.Time {
	if e.Now != nil {
		return e.Now().UTC()
	}
	return time.Now().UTC()
}

// nameRe: a Kubernetes object / container name; kindRe: a kind or resource name (cronjob, cronjobs.batch, Deployment).
var (
	nameRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`)
	kindRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]*(\.[a-z0-9.-]+)?$`)
)

func str(f map[string]any, k string) string {
	s, _ := f[k].(string)
	return strings.TrimSpace(s)
}

// Plan: the argv the change runs, checked (an error = refused before anything runs).
func (e *Executor) Plan(change contract.FixSpec) ([]string, error) {
	f := change.Fields
	kind, name, ns := str(f, "kind"), str(f, "name"), str(f, "namespace")
	if !kindRe.MatchString(kind) {
		return nil, fmt.Errorf("kind %q is not a resource name", kind)
	}
	if !nameRe.MatchString(name) {
		return nil, fmt.Errorf("name %q is not an object name", name)
	}
	if ns != "" && !nameRe.MatchString(ns) {
		return nil, fmt.Errorf("namespace %q is not a namespace name", ns)
	}
	nsArgs := []string{}
	if ns != "" {
		nsArgs = []string{"-n", ns}
	}
	ref := strings.ToLower(kind) + "/" + name
	switch change.Op {
	case OpRestart:
		switch strings.ToLower(kind) {
		case "deployment", "deploy", "statefulset", "sts", "daemonset", "ds":
			return append(append([]string{"rollout", "restart"}, nsArgs...), ref), nil
		case "pod", "po":
			return append(append([]string{"delete", "pod", "--wait=false"}, nsArgs...), name), nil
		}
		return nil, fmt.Errorf("restart: kind %s is not a Deployment, StatefulSet, DaemonSet or Pod", kind)
	case OpExec:
		cmd := str(f, "command")
		if cmd == "" {
			return nil, errors.New("exec: command is required")
		}
		args := append([]string{"exec"}, nsArgs...)
		args = append(args, ref)
		if c := str(f, "container"); c != "" {
			if !nameRe.MatchString(c) {
				return nil, fmt.Errorf("exec: container %q is not a container name", c)
			}
			args = append(args, "-c", c)
		}
		return append(args, "--", "sh", "-c", cmd), nil
	case OpDelete:
		return append(append([]string{"delete", "--wait=false"}, nsArgs...), ref), nil
	case OpPatch:
		pt := str(f, "patch_type")
		if pt == "" {
			pt = "merge"
		}
		if pt != "merge" && pt != "json" && pt != "strategic" {
			return nil, fmt.Errorf("k8s-patch: patch_type %q: want merge, json or strategic", pt)
		}
		p := str(f, "patch")
		if !json.Valid([]byte(p)) {
			return nil, errors.New("k8s-patch: patch is not JSON")
		}
		return append(append([]string{"patch"}, nsArgs...), ref, "--type", pt, "-p", p), nil
	}
	return nil, fmt.Errorf("op %s/%s is not a structured live op", change.Plugin, change.Op)
}

// owned: for a pod restart, a controller owns the pod (deleting a bare pod would remove it for good).
func (e *Executor) owned(ctx context.Context, ns, name string) error {
	args := []string{"get", "pod", name, "-o", "jsonpath={.metadata.ownerReferences[*].kind}"}
	if ns != "" {
		args = append(args, "-n", ns)
	}
	out, code, err := e.kubectl(ctx, args)
	switch {
	case err != nil:
		return err
	case code != 0:
		return fmt.Errorf("restart: cannot read pod %s: %s", name, cut(out, 300))
	case strings.TrimSpace(out) == "":
		return fmt.Errorf("restart: pod %s has no owner; deleting it would not recreate it", name)
	}
	return nil
}

func (e *Executor) kubectl(ctx context.Context, args []string) (string, int, error) {
	bin := e.Kubectl
	if bin == "" {
		bin = "kubectl"
	}
	to := e.Timeout
	if to <= 0 {
		to = defaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, to)
	defer cancel()
	r := e.R
	if r == nil {
		r = Exec{}
	}
	return r.Run(ctx, append([]string{bin, "--kubeconfig", e.Kubeconfig}, args...), nil, "")
}

// Apply runs one structured op: audit the intent, run, audit the result. A non-zero exit is a refusal (OK false,
// the output in Error), not a platform failure.
func (e *Executor) Apply(ctx context.Context, change contract.FixSpec, proposal string) (contract.PluginResponse, error) {
	resp := contract.PluginResponse{Schema: contract.SchemaPlugin}
	if e.Kubeconfig == "" {
		return resp, errors.New("live: no kubeconfig configured")
	}
	args, err := e.Plan(change)
	if err != nil {
		resp.Error = err.Error()
		return resp, nil
	}
	if change.Op == OpRestart && strings.EqualFold(str(change.Fields, "kind"), "pod") {
		if err := e.owned(ctx, str(change.Fields, "namespace"), str(change.Fields, "name")); err != nil {
			resp.Error = err.Error()
			return resp, nil
		}
	}
	line := "kubectl " + strings.Join(quoteAll(args), " ")
	op := Plugin + "/" + change.Op
	if err := e.Audit.Write(Record{At: e.now(), Proposal: proposal, Op: op, Phase: "intent", Command: line}); err != nil {
		return resp, err
	}
	start := time.Now()
	out, code, rerr := e.kubectl(ctx, args)
	rec := Record{At: e.now(), Proposal: proposal, Op: op, Phase: "result", Command: line, Exit: &code, Output: out,
		DurationMS: time.Since(start).Milliseconds()}
	if rerr != nil {
		rec.Error = rerr.Error()
	}
	if err := e.Audit.Write(rec); err != nil {
		return resp, err
	}
	if rerr != nil {
		return resp, fmt.Errorf("live: %s: %w", op, rerr)
	}
	shown := cut(e.Audit.redact(strings.TrimSpace(out)), 300)
	if code != 0 {
		resp.Error = fmt.Sprintf("%s exit %d: %s", line, code, shown)
		return resp, nil
	}
	resp.OK, resp.Summary = true, fmt.Sprintf("%s: %s", line, shown)
	return resp, nil
}

func quoteAll(args []string) []string {
	out := make([]string, len(args))
	for i, a := range args {
		if a == "" || strings.ContainsAny(a, " \t\n'\"$`\\|&;<>(){}*?#") {
			a = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
		out[i] = a
	}
	return out
}

func cut(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
