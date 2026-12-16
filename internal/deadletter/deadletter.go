// Package deadletter: the incidents' dead letters (A5 intake design v0.1 §2.3, step 3; switch dead_letter.max_failures).
// A plugin of the loop's server.DeadLetterPolicy: every failed step of an incident not yet handed to a forge (open,
// diagnosing, diagnosed, proposed: an ordinary error of the diagnoser or the proposer, a panic or a timeout, a
// diagnosis cancelled at pass_max) is counted on the incident itself — the annotation AnnotationFailures of its symptom, so a restart loses nothing — and
// at MaxFailures within Window the incident is parked: the loop ends it report only for a human with the note this
// policy writes, and the annotation admission.AnnotationDeadLetter keeps it from ever being proposed. Nothing is
// deleted. Memory: one counter per step and cause; disk: one bounded annotation per incident.
package deadletter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/MIERAI/remedy-platform/internal/admission"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/regress"
	"github.com/MIERAI/remedy-platform/internal/supervise"
)

// AnnotationFailures: on an incident's symptom: its current run of failures (JSON Failures).
const AnnotationFailures = "remedy.failures"

// Defaults (the design's suggestion).
const (
	DefaultMaxFailures = 5
	DefaultWindow      = 2 * time.Hour
	// ErrorMax: the bytes of the last error kept on the incident (redacted first).
	ErrorMax = 200
)

// Steps (from the incident's state when the failure was counted).
const (
	StepDiagnose = "diagnose"
	StepPropose  = "propose"
)

// Causes.
const (
	CauseError     = "error"     // an ordinary error of the plugin
	CausePanic     = "panic"     // the step panicked
	CauseTimeout   = "timeout"   // a supervised call overran its bound
	CauseCancelled = "cancelled" // the pass ended it (pass_max)
)

// Failures: one incident's current run of failures (the same step; a failure of another step, or one after Window
// since the first, starts a new run).
type Failures struct {
	Step  string    `json:"step"`
	Cause string    `json:"cause"` // of the last failure
	Count int       `json:"count"`
	First time.Time `json:"first"`
	Last  time.Time `json:"last"`
	Error string    `json:"error"` // the last error, redacted, at most ErrorMax bytes
}

// Of: the failures recorded on inc (nil = none or unreadable).
func Of(inc port.Incident) *Failures {
	raw := inc.Symptom.Annotations[AnnotationFailures]
	if raw == "" {
		return nil
	}
	var f Failures
	if json.Unmarshal([]byte(raw), &f) != nil {
		return nil
	}
	return &f
}

// Policy: the dead-letter policy (server.DeadLetterPolicy).
type Policy struct {
	MaxFailures int           // 0 = DefaultMaxFailures
	Window      time.Duration // 0 = DefaultWindow

	mu     sync.Mutex
	parked map[[2]string]int64 // step, cause → incidents parked
}

// stepOf: the step a failure of an incident in this state is of ("" = not counted). An incident with an open PR or an
// applied fix (pr-open, merged, verifying) is never parked: report only would drop the tracking of a real PR or of a
// fix already live (and a forge outage would park every open PR); its failures stay errors of the pass, as before.
func stepOf(state string) string {
	switch state {
	case admission.StateOpen, admission.StateDiagnosing:
		return StepDiagnose
	case admission.StateDiagnosed, admission.StateProposed:
		return StepPropose
	}
	return ""
}

func causeOf(err error) string {
	var f *supervise.Fault
	switch {
	case errors.As(err, &f) && f.Cause == supervise.Panic:
		return CausePanic
	case errors.As(err, &f) && f.Cause == supervise.Timeout:
		return CauseTimeout
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded), errors.As(err, &f) && f.Cause == supervise.Cancelled:
		return CauseCancelled
	}
	return CauseError
}

// summary: err redacted, cut at ErrorMax bytes on a rune boundary.
func summary(err error) string {
	if err == nil {
		return ""
	}
	s := regress.RedactText(strings.ToValidUTF8(err.Error(), "?"))
	if len(s) <= ErrorMax {
		return s
	}
	cut := ErrorMax
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// Failed: one failure of inc (the stored incident). Returns the incident to write (nil = not counted: a state no step
// retries, or already parked), the note it is parked with ("" = not yet) and the run's count.
func (p *Policy) Failed(inc port.Incident, err error, now time.Time) (*port.Incident, string, int) {
	step := stepOf(inc.State)
	if step == "" || admission.DeadLettered(inc) {
		return nil, "", 0
	}
	max, window := p.MaxFailures, p.Window
	if max <= 0 {
		max = DefaultMaxFailures
	}
	if window <= 0 {
		window = DefaultWindow
	}
	f := Of(inc)
	if f == nil || f.Step != step || now.Sub(f.First) > window {
		f = &Failures{Step: step, First: now}
	}
	f.Count++
	f.Cause, f.Last, f.Error = causeOf(err), now, summary(err)
	raw, _ := json.Marshal(f)
	ann := make(map[string]string, len(inc.Symptom.Annotations)+2) // a copy: symptom maps are shared
	for k, v := range inc.Symptom.Annotations {
		ann[k] = v
	}
	ann[AnnotationFailures] = string(raw)
	out := inc
	out.Symptom.Annotations = ann
	out.UpdatedAt = now
	if f.Count < max {
		return &out, "", f.Count
	}
	ann[admission.AnnotationDeadLetter] = step + ":" + f.Cause
	p.mu.Lock()
	if p.parked == nil {
		p.parked = map[[2]string]int64{}
	}
	p.parked[[2]string{step, f.Cause}]++
	p.mu.Unlock()
	return &out, i18n.T("deadletter.parked", f.Count, f.Last.Sub(f.First).Round(time.Second).String(), step, f.Cause, f.Error), f.Count
}

// WriteMetrics: remedy_dead_letters_total{step,cause} in the Prometheus text format (nil = nothing).
func (p *Policy) WriteMetrics(w io.Writer) error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	keys := make([][2]string, 0, len(p.parked))
	for k := range p.parked {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i][0]+"\x00"+keys[i][1] < keys[j][0]+"\x00"+keys[j][1] })
	var b strings.Builder
	b.WriteString("# HELP remedy_dead_letters_total Incidents parked report-only because their steps failed too often.\n" +
		"# TYPE remedy_dead_letters_total counter\n")
	for _, k := range keys {
		fmt.Fprintf(&b, "remedy_dead_letters_total{step=%q,cause=%q} %d\n", k[0], k[1], p.parked[k])
	}
	p.mu.Unlock()
	_, err := io.WriteString(w, b.String())
	return err
}

// Entry: one parked incident, for `remedy deadletter list`.
type Entry struct {
	Incident string
	Alert    string
	Parked   string // <step>:<cause>
	Failures Failures
	At       time.Time // when it was parked (its last update while report-only), or closed
	State    string
}

// List: the parked incidents among incs, most recently parked first.
func List(incs []port.Incident) []Entry {
	var out []Entry
	for _, inc := range incs {
		if !admission.DeadLettered(inc) {
			continue
		}
		e := Entry{Incident: inc.ID, Alert: inc.Symptom.Labels["alertname"], Parked: inc.Symptom.Annotations[admission.AnnotationDeadLetter], State: inc.State, At: inc.UpdatedAt}
		if f := Of(inc); f != nil {
			e.Failures = *f
			e.At = f.Last
		}
		out = append(out, e)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.After(out[j].At) })
	return out
}
