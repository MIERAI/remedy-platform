package cascade

// Batching under an alert storm (A5 intake design v0.1 §2.2, step 5; switch intake.storm, default off). Without it a
// storm of alerts is admitted as it arrives: the first incidents of a wave (often downstream symptoms that alert
// before their root) are diagnosed first, and every incident not held or correlated is a model run in the same pass.
// With it, the policy keeps a little state between rounds:
//
//   - storm: at least Threshold incidents opened within Window → storm, until the count stays below half of it for
//     Quiet;
//   - collect: during a storm a new incident waits Collect after it was opened before it may be diagnosed, so the wave
//     is in and the root-first order sees it whole;
//   - cap: during a storm at most MaxPerRound incidents are admitted for diagnosis per admission round (the first ones
//     of the root-first order, first tries before retries of incidents whose diagnosis failed); the rest wait for the
//     next round, which sees the first ones' diagnoses (the holds and the correlations follow them).
//
// The state is kept in memory (serve); a process that runs one pass (`remedy once`) counts the incidents of the store
// that are open or diagnosed and were opened within Window, so it sees a storm going on, but each such process starts
// a storm of its own (its lines and metrics end with it).
//
// Waiting writes nothing and drops nothing: a waiting incident is decided again in the next round. Holds, closes and
// correlations are never delayed — only diagnoses (the model runs). The operator sees a line per pass interval while a
// storm lasts and a summary when it ends (Lines), and /metrics (WriteMetrics). The inbox merge (MergeInbox) keeps
// only the first of an alert's repeated webhook deliveries waiting in the inbox.

import (
	"fmt"
	"io"
	"sort"
	"sync"
	"time"

	"github.com/MIERAI/remedy-platform/internal/admission"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// StormOptions: intake.storm. Zero fields take the defaults below.
type StormOptions struct {
	Threshold   int           // incidents opened within Window that make a storm (default 20)
	Window      time.Duration // default 2m
	Collect     time.Duration // a new incident waits this long during a storm (default 30s)
	MaxPerRound int           // diagnoses admitted per admission round during a storm (default 10)
	Quiet       time.Duration // the storm ends after this long below Threshold/2 (default 10m)
}

// Storm defaults (A5 design §2.2).
const (
	DefaultStormThreshold   = 20
	DefaultStormWindow      = 2 * time.Minute
	DefaultStormCollect     = 30 * time.Second
	DefaultStormMaxPerRound = 10
	DefaultStormQuiet       = 10 * time.Minute
)

// WithDefaults: o with every zero field set to its default.
func (o StormOptions) WithDefaults() StormOptions {
	if o.Threshold <= 0 {
		o.Threshold = DefaultStormThreshold
	}
	if o.Window <= 0 {
		o.Window = DefaultStormWindow
	}
	if o.Collect <= 0 {
		o.Collect = DefaultStormCollect
	}
	if o.MaxPerRound <= 0 {
		o.MaxPerRound = DefaultStormMaxPerRound
	}
	if o.Quiet <= 0 {
		o.Quiet = DefaultStormQuiet
	}
	return o
}

// StormSummary: one storm, as the operator sees it.
type StormSummary struct {
	Start, End time.Time // End zero: still on
	Incidents  int       // incidents opened during the storm (the wave that started it included)
	Peak       int       // most incidents opened within Window
	Admitted   int       // incidents admitted for diagnosis during the storm
	Waiting    int       // incidents waiting in the latest round (collect or cap)
	MaxWaiting int       // most incidents waiting in one round
}

// Storm: the storm state (one per loop). Safe for concurrent use.
type Storm struct {
	Opt StormOptions // read once: NewStorm sets the defaults

	mu       sync.Mutex
	seen     map[string]time.Time // incident id → opened, for the incidents opened within Window
	counted  map[string]bool      // incidents of the current storm
	admitted map[string]bool      // incidents of the current storm admitted for diagnosis
	on       bool
	calm     time.Time // since when below half the threshold (zero: not calm)
	cur      StormSummary
	ended    []StormSummary // ended since the last Lines
	storms   int            // storms started
	merged   int            // inbox deliveries merged (MergeInbox)
}

// NewStorm: a storm state with o's defaults filled in.
func NewStorm(o StormOptions) *Storm {
	return &Storm{Opt: o.WithDefaults(), seen: map[string]time.Time{}}
}

// apply: the round's decisions with the storm's collect and cap applied (out unchanged outside a storm). seen: the
// incidents the round knows of (to be admitted, and the store's open and diagnosed ones), counted when opened within
// Window — so a process that starts in the middle of a storm (`remedy once` runs one pass per process) sees it.
func (s *Storm) apply(seen []port.Incident, out []admission.Decision, now time.Time) []admission.Decision {
	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.Opt
	from := now.Add(-o.Window)
	for _, inc := range seen {
		if _, ok := s.seen[inc.ID]; !ok && inc.CreatedAt.After(from) {
			s.seen[inc.ID] = inc.CreatedAt
			if s.on && !s.counted[inc.ID] {
				s.counted[inc.ID] = true
				s.cur.Incidents++
			}
		}
	}
	n := 0
	for id, at := range s.seen {
		if at.After(from) {
			n++
		} else {
			delete(s.seen, id)
		}
	}
	switch {
	case !s.on && n >= o.Threshold:
		s.on, s.calm, s.storms = true, time.Time{}, s.storms+1
		s.cur = StormSummary{Start: now, Incidents: n}
		s.counted, s.admitted = map[string]bool{}, map[string]bool{}
		for id := range s.seen {
			s.counted[id] = true
		}
	case s.on && 2*n < o.Threshold:
		if s.calm.IsZero() {
			s.calm = now
		}
		if now.Sub(s.calm) >= o.Quiet {
			s.cur.End, s.on = now, false
			s.ended = append(s.ended, s.cur)
			s.counted, s.admitted = nil, nil
		}
	case s.on:
		s.calm = time.Time{}
	}
	if !s.on {
		return out
	}
	s.cur.Peak = max(s.cur.Peak, n)
	// first tries before retries (an incident still diagnosing failed before): a few incidents whose diagnosis keeps
	// failing must not take the round's places from the new ones (the root among them)
	admitted, waiting := 0, 0
	for _, retry := range []bool{false, true} {
		for i := range out {
			d := &out[i]
			if d.Action != admission.Diagnose || (d.Incident.State == admission.StateDiagnosing) != retry {
				continue
			}
			if now.Sub(d.Incident.CreatedAt) < o.Collect || admitted >= o.MaxPerRound {
				d.Action = admission.Wait
				waiting++
				continue
			}
			admitted++
			if !s.admitted[d.Incident.ID] {
				s.admitted[d.Incident.ID] = true
				s.cur.Admitted++
			}
		}
	}
	if waiting > 0 { // the loop queues the Diagnose decisions in order: first tries ahead of retries
		sort.SliceStable(out, func(i, j int) bool { return retryRank(out[i]) < retryRank(out[j]) })
	}
	s.cur.Waiting = waiting
	s.cur.MaxWaiting = max(s.cur.MaxWaiting, waiting)
	return out
}

// retryRank: 0 a first try to diagnose, 1 a retry, 2 anything else (order among the round's decisions).
func retryRank(d admission.Decision) int {
	switch {
	case d.Action != admission.Diagnose:
		return 2
	case d.Incident.State == admission.StateDiagnosing:
		return 1
	}
	return 0
}

// Current: the storm going on (ok false: none).
func (s *Storm) Current() (StormSummary, bool) {
	if s == nil {
		return StormSummary{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cur, s.on
}

// Lines: for the operator, once per pass interval: a summary of each storm that ended since the last call, and a line
// for the storm going on (nil: none).
func (s *Storm) Lines() []string {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, e := range s.ended {
		out = append(out, i18n.T("intake.storm-ended", e.Start.UTC().Format(time.RFC3339), e.End.Sub(e.Start).Round(time.Second),
			e.Incidents, e.Peak, e.Admitted, e.MaxWaiting))
	}
	s.ended = nil
	if s.on {
		c := s.cur
		out = append(out, i18n.T("intake.storm-on", c.Start.UTC().Format(time.RFC3339), c.Incidents, c.Admitted, c.Waiting))
	}
	return out
}

// MergeInbox: in with the firing alerts dropped whose fingerprint already waits in the inbox (inbox, then the earlier
// alerts of in) as firing — a repeated delivery of the same alert. A resolved notice in between ends the run: the
// firing alert after it is kept. The loop's intake would skip each dropped alert anyway (one incident per open
// fingerprint, the first alert's symptom); merged here, the inbox does not grow with repeated deliveries. Read only on
// inbox.
func (s *Storm) MergeInbox(inbox, in []contract.Symptom) []contract.Symptom {
	firing := map[string]bool{}
	for _, sy := range inbox {
		firing[sy.Fingerprint] = sy.EndsAt == nil
	}
	out := in[:0:0]
	n := 0
	for _, sy := range in {
		if sy.EndsAt == nil && firing[sy.Fingerprint] {
			n++
			continue
		}
		firing[sy.Fingerprint] = sy.EndsAt == nil
		out = append(out, sy)
	}
	if n > 0 {
		s.mu.Lock()
		s.merged += n
		s.mu.Unlock()
	}
	return out
}

// WriteMetrics: remedy_intake_storm (0/1), remedy_intake_waiting, remedy_intake_storms_total and
// remedy_intake_inbox_merged_total (nil: nothing).
func (s *Storm) WriteMetrics(w io.Writer) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	on, waiting, storms, merged := 0, 0, s.storms, s.merged
	if s.on {
		on, waiting = 1, s.cur.Waiting
	}
	s.mu.Unlock()
	_, err := fmt.Fprintf(w, "# HELP remedy_intake_storm 1 while the intake is in an alert storm (intake.storm).\n# TYPE remedy_intake_storm gauge\nremedy_intake_storm %d\n"+
		"# HELP remedy_intake_waiting Incidents waiting for a diagnosis in the latest admission round of a storm (collect, per-round cap).\n# TYPE remedy_intake_waiting gauge\nremedy_intake_waiting %d\n"+
		"# HELP remedy_intake_storms_total Alert storms started.\n# TYPE remedy_intake_storms_total counter\nremedy_intake_storms_total %d\n"+
		"# HELP remedy_intake_inbox_merged_total Repeated webhook deliveries of an alert already waiting in the inbox, merged.\n# TYPE remedy_intake_inbox_merged_total counter\nremedy_intake_inbox_merged_total %d\n",
		on, waiting, storms, merged)
	return err
}
