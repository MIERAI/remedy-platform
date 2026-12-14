// Package supervise: the kernel's supervision of the plugin calls it makes per incident (architecture v2 §3 item 2,
// §5 "let it crash + supervise"; design §6.28). A call that panics is recovered, a call that runs past its timeout is
// abandoned; either is a *Fault — that stage abstains, or that provider's call failed — logged with its stack, written
// to the incident's trace and counted, and the pipeline goes on. Not here: out-of-process plugins, restart limits and
// escalation ladders (an abandoned call's goroutine is left to finish on its own).
package supervise

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"runtime/debug"
	"sort"
	"sync"
	"time"

	"github.com/MIERAI/remedy-platform/internal/regress"
	"github.com/MIERAI/remedy-platform/internal/trace"
)

// Kind: what kind of plugin call is supervised (the key of its timeout and of its counter).
type Kind string

// Kinds.
const (
	Context  Kind = "context"  // a context provider's Enrich
	Rules    Kind = "rules"    // the rule stage as a whole (its source queries are supervised one by one as source)
	Source   Kind = "source"   // a source query of the rule engine
	Stage    Kind = "stage"    // a model-free stage
	AI       Kind = "ai"       // the AI fallback diagnoser (its model calls) and its revision of a refused change
	Gate     Kind = "gate"     // an accuracy-gate question
	Verify   Kind = "verify"   // the verifier's health check and regression watch
	Scan     Kind = "scan"     // an intake scanner
	Incident Kind = "incident" // the safety net around one incident's step (recover only, no timeout)
)

// Kinds: every kind (configuration check).
var Kinds = []Kind{Context, Rules, Source, Stage, AI, Gate, Verify, Scan}

// Defaults: the bound of a kind the configuration does not name (0 = no bound of its own; the call still ends when its
// context does). Why each value: design §6.28.
var Defaults = map[Kind]time.Duration{Stage: time.Minute, Verify: 5 * time.Minute, Scan: 5 * time.Minute}

// Timeouts: per-kind bounds (supervise.timeouts); a kind not in the map has its default, ≤ 0 = no bound.
type Timeouts map[Kind]time.Duration

// Of: the bound of kind k.
func (t Timeouts) Of(k Kind) time.Duration {
	if d, ok := t[k]; ok {
		return d
	}
	return Defaults[k]
}

// Causes of a Fault.
const (
	Panic     = "panic"
	Timeout   = "timeout"
	Cancelled = "cancelled" // ctx ended first: the pass's own cancellation, not the plugin's fault (not recorded)
	Suspended = "suspended" // not called: it faulted Intensity.Limit times within the window (restart intensity)
)

// Fault: a supervised call that did not return normally. Its results are absent. Unwrap gives ctx's error when the
// call was abandoned because ctx ended.
type Fault struct {
	Kind  Kind
	Name  string
	Cause string
	Msg   string
	err   error
}

func (f *Fault) Error() string { return fmt.Sprintf("%s %s: %s: %s", f.Kind, f.Name, f.Cause, f.Msg) }
func (f *Fault) Unwrap() error { return f.err }

// IsFault: err is a *Fault (the call's results are absent).
func IsFault(err error) bool {
	var f *Fault
	return errors.As(err, &f)
}

// Call runs fn under supervision: in its own goroutine, with ctx bounded by timeout (> 0). A panic or a call that
// overruns the bound returns a *Fault (logged, traced, counted); ctx ending first returns a *Fault of cause cancelled
// (not counted). Otherwise fn's own results. fn must work on copies only: an abandoned fn keeps running.
func Call[T any](ctx context.Context, kind Kind, name string, timeout time.Duration, fn func(context.Context) (T, error)) (T, error) {
	if Suspend(kind, name) {
		var zero T
		return zero, suspended(ctx, kind, name)
	}
	cctx, cancel := ctx, context.CancelFunc(func() {})
	if timeout > 0 {
		cctx, cancel = context.WithTimeout(ctx, timeout)
	}
	defer cancel()
	type result struct {
		v     T
		err   error
		fault *Fault
	}
	ch := make(chan result, 1)
	go func() {
		var res result
		defer func() {
			if p := recover(); p != nil {
				res = result{fault: panicked(ctx, kind, name, p)}
			}
			ch <- res
		}()
		res.v, res.err = fn(cctx)
	}()
	var zero T
	var res result
	select {
	case res = <-ch:
	case <-cctx.Done():
		select {
		case res = <-ch: // answered just in time: keep the answer
		default:
			if err := ctx.Err(); err != nil {
				return zero, &Fault{Kind: kind, Name: name, Cause: Cancelled, Msg: err.Error(), err: err}
			}
			return zero, report(ctx, &Fault{Kind: kind, Name: name, Cause: Timeout, Msg: "no answer within " + timeout.String()})
		}
	}
	switch {
	case res.fault != nil:
		return zero, res.fault
	case res.err != nil && ctx.Err() == nil && errors.Is(cctx.Err(), context.DeadlineExceeded):
		// fn gave up on our bound: a timeout as well
		return zero, report(ctx, &Fault{Kind: kind, Name: name, Cause: Timeout, Msg: timeout.String() + ": " + res.err.Error()})
	}
	return res.v, res.err
}

// Recover: deferred directly (`defer supervise.Recover(ctx, kind, name, onFault)`), turns a panic of the surrounding
// function into a *Fault handed to onFault — the safety net around one incident's step, in the caller's goroutine.
func Recover(ctx context.Context, kind Kind, name string, onFault func(error)) {
	if p := recover(); p != nil {
		onFault(panicked(ctx, kind, name, p))
	}
}

func panicked(ctx context.Context, kind Kind, name string, p any) *Fault {
	f := &Fault{Kind: kind, Name: name, Cause: Panic, Msg: regress.RedactText(fmt.Sprint(p))}
	slog.Error("supervise: panic", "kind", kind, "name", name, "panic", f.Msg, "stack", string(debug.Stack()))
	return report(ctx, f)
}

func report(ctx context.Context, f *Fault) *Fault {
	if f.Cause == Timeout {
		slog.Error("supervise: timeout", "kind", f.Kind, "name", f.Name, "msg", f.Msg)
	}
	trace.FromContext(ctx).Fault(trace.Fault{Kind: string(f.Kind), Name: f.Name, Cause: f.Cause, Msg: f.Msg})
	mu.Lock()
	counts[[2]string{string(f.Kind), f.Cause}]++
	if f.Cause == Panic || f.Cause == Timeout {
		k := [2]string{string(f.Kind), f.Name}
		history[k] = append(history[k], intensity.now())
	}
	mu.Unlock()
	return f
}

// Intensity: the restart intensity of the supervised calls (Erlang/OTP; architecture v2 §5; restart_limit.intensity):
// a call (kind + name) that panicked or timed out Limit times within Window is not made again until Backoff after its
// last fault — it returns a *Fault of cause suspended at once (what the caller does with any fault: that stage
// abstains, that provider's change is dropped, ...). Limit 0 = off (as before).
type Intensity struct {
	Limit   int
	Window  time.Duration
	Backoff time.Duration
	Now     func() time.Time // nil = time.Now
}

func (i Intensity) now() time.Time {
	if i.Now != nil {
		return i.Now()
	}
	return time.Now()
}

// SetIntensity sets the process's restart intensity and forgets the fault history; the returned func restores the
// previous one.
func SetIntensity(i Intensity) (restore func()) {
	mu.Lock()
	prev := intensity
	intensity, history = i, map[[2]string][]time.Time{}
	mu.Unlock()
	return func() {
		mu.Lock()
		intensity, history = prev, map[[2]string][]time.Time{}
		mu.Unlock()
	}
}

// AtLimit: kind + name panicked or timed out Intensity.Limit times within the window (false when off); n = how many.
func AtLimit(kind Kind, name string) (n int, at bool) {
	mu.Lock()
	defer mu.Unlock()
	n = len(recent(kind, name))
	return n, intensity.Limit > 0 && n >= intensity.Limit
}

// Suspend: kind + name is at its restart intensity and within its backoff: do not call it.
func Suspend(kind Kind, name string) bool {
	mu.Lock()
	defer mu.Unlock()
	r := recent(kind, name)
	return intensity.Limit > 0 && len(r) >= intensity.Limit && intensity.now().Before(r[len(r)-1].Add(intensity.Backoff))
}

// recent: under mu.
func recent(kind Kind, name string) []time.Time {
	if intensity.Limit <= 0 {
		return nil
	}
	k := [2]string{string(kind), name}
	from := intensity.now().Add(-intensity.Window)
	ts := history[k]
	for len(ts) > 0 && ts[0].Before(from) {
		ts = ts[1:]
	}
	history[k] = ts
	return ts
}

func suspended(ctx context.Context, kind Kind, name string) *Fault {
	f := &Fault{Kind: kind, Name: name, Cause: Suspended, Msg: "restart intensity reached: backing off"}
	trace.FromContext(ctx).Fault(trace.Fault{Kind: string(f.Kind), Name: f.Name, Cause: f.Cause, Msg: f.Msg})
	mu.Lock()
	counts[[2]string{string(kind), Suspended}]++
	mu.Unlock()
	return f
}

var (
	mu        sync.Mutex
	counts    = map[[2]string]int64{}
	intensity Intensity                     // off
	history   = map[[2]string][]time.Time{} // kind + name → its panics / timeouts within the window
)

// Count: the faults of kind and cause so far (this process).
func Count(kind Kind, cause string) int64 {
	mu.Lock()
	defer mu.Unlock()
	return counts[[2]string{string(kind), cause}]
}

// WriteMetrics: the counters in the Prometheus text format (served on /metrics by `remedy serve`).
func WriteMetrics(w io.Writer) error {
	mu.Lock()
	keys := make([][2]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i][0]+keys[i][1] < keys[j][0]+keys[j][1] })
	out := "# HELP remedy_supervised_faults_total Supervised plugin calls that panicked, ran past their timeout, or were not made (suspended: restart intensity).\n" +
		"# TYPE remedy_supervised_faults_total counter\n"
	for _, k := range keys {
		out += fmt.Sprintf("remedy_supervised_faults_total{kind=%q,cause=%q} %d\n", k[0], k[1], counts[k])
	}
	mu.Unlock()
	_, err := io.WriteString(w, out)
	return err
}
