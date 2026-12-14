package supervise

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/trace"
)

func TestCall(t *testing.T) {
	ctx := context.Background()
	// an ordinary answer and an ordinary error pass through
	if v, err := Call(ctx, Stage, "ok", time.Second, func(context.Context) (int, error) { return 7, nil }); v != 7 || err != nil {
		t.Fatalf("%d %v", v, err)
	}
	boom := errors.New("boom")
	if v, err := Call(ctx, Source, "err", 0, func(context.Context) (int, error) { return 3, boom }); v != 3 || err != boom {
		t.Fatalf("%d %v", v, err)
	}
	// a panic: a Fault with the (redacted) value, counted
	n := Count(Stage, Panic)
	_, err := Call(ctx, Stage, "p", 0, func(context.Context) (int, error) { panic("password=hunter2 broke") })
	var f *Fault
	if !errors.As(err, &f) || f.Cause != Panic || strings.Contains(f.Msg, "hunter2") || Count(Stage, Panic) != n+1 {
		t.Fatalf("%+v", err)
	}
	// a hang that ignores ctx: abandoned at the bound
	release := make(chan struct{})
	defer close(release)
	_, err = Call(ctx, AI, "hang", 20*time.Millisecond, func(context.Context) (int, error) { <-release; return 1, nil })
	if !errors.As(err, &f) || f.Cause != Timeout {
		t.Fatalf("hang: %v", err)
	}
	// a call that gives up on the bound itself is a timeout too
	_, err = Call(ctx, AI, "ctx", 20*time.Millisecond, func(c context.Context) (int, error) { <-c.Done(); return 0, c.Err() })
	if !errors.As(err, &f) || f.Cause != Timeout {
		t.Fatalf("honours ctx: %v", err)
	}
	// the caller's own cancellation is not the plugin's fault (not counted), and still unwraps to it
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	n = Count(Verify, Cancelled)
	_, err = Call(cctx, Verify, "c", 0, func(context.Context) (int, error) { <-release; return 1, nil })
	if !errors.As(err, &f) || f.Cause != Cancelled || !errors.Is(err, context.Canceled) || Count(Verify, Cancelled) != n {
		t.Fatalf("cancelled: %v", err)
	}
}

func TestRecoverAndTrace(t *testing.T) {
	var evs []trace.Event
	tr := &trace.Tracer{Sink: func(e trace.Event) { evs = append(evs, e) }}
	ctx, rec := tr.Begin(context.Background(), port.Incident{ID: "inc-1"}, time.Now(), false)
	var got error
	func() {
		defer Recover(ctx, Incident, "inc-1", func(err error) { got = err })
		panic("step bug")
	}()
	if !IsFault(got) {
		t.Fatalf("%v", got)
	}
	_, _ = Call(ctx, Stage, "s", 0, func(context.Context) (int, error) { panic("x") })
	if err := rec.End(trace.Decision{}); err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, e := range evs {
		if e.Fault != nil {
			kinds = append(kinds, e.Fault.Kind+"/"+e.Fault.Cause)
		}
	}
	if strings.Join(kinds, ",") != "incident/panic,stage/panic" {
		t.Fatalf("trace faults %v", kinds)
	}
	var b strings.Builder
	if err := WriteMetrics(&b); err != nil || !strings.Contains(b.String(), `remedy_supervised_faults_total{kind="stage",cause="panic"}`) {
		t.Fatalf("%v\n%s", err, b.String())
	}
}

func TestTimeoutsOf(t *testing.T) {
	if Timeouts(nil).Of(Stage) != time.Minute || Timeouts(nil).Of(AI) != 0 {
		t.Fatal("defaults")
	}
	if (Timeouts{Stage: 0}).Of(Stage) != 0 || (Timeouts{AI: time.Second}).Of(AI) != time.Second {
		t.Fatal("configured")
	}
}

// Restart intensity: a call that panicked Limit times within the window is not made until Backoff after its last
// fault (a *Fault of cause suspended, counted); off = every call made.
func TestIntensity(t *testing.T) {
	now := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	restore := SetIntensity(Intensity{Limit: 2, Window: 30 * time.Minute, Backoff: 10 * time.Minute, Now: func() time.Time { return now }})
	defer restore()
	calls := 0
	boom := func(context.Context) (int, error) { calls++; panic("bug") }
	call := func() error { _, err := Call(context.Background(), Stage, "boom", 0, boom); return err }
	_, _ = call(), call()
	if n, at := AtLimit(Stage, "boom"); n != 2 || !at {
		t.Fatalf("at limit: %d %v", n, at)
	}
	before := Count(Stage, Suspended)
	var f *Fault
	if err := call(); !errors.As(err, &f) || f.Cause != Suspended || calls != 2 || Count(Stage, Suspended) != before+1 {
		t.Fatalf("suspended: %v (%d calls)", err, calls)
	}
	if _, err := Call(context.Background(), Stage, "other", 0, func(context.Context) (int, error) { return 1, nil }); err != nil {
		t.Fatalf("another call: %v", err)
	}
	now = now.Add(11 * time.Minute)
	if _, _ = call(), 0; calls != 3 {
		t.Fatalf("after the backoff: %d calls", calls)
	}
	now = now.Add(time.Hour) // out of the window: forgotten
	if n, at := AtLimit(Stage, "boom"); n != 0 || at {
		t.Fatalf("window: %d %v", n, at)
	}
	restore()
	for range 5 {
		_ = call()
	}
	if calls != 8 {
		t.Fatalf("off: %d calls", calls)
	}
}
