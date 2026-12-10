package main

// Where the time of a reset goes (2026-12-11): every part of resetAt and the gate is timed, logged on one line and kept
// in clean.json, so an optimization starts from measured numbers.

import (
	"fmt"
	"strings"
	"time"
)

// phaseSec: one part of a reset and how long it took.
type phaseSec struct {
	Name string  `json:"name"`
	Sec  float64 `json:"sec"`
}

type phaseTimer struct {
	last time.Time
	ps   []phaseSec
}

func newPhaseTimer() *phaseTimer { return &phaseTimer{last: time.Now()} }

// mark closes the part that began at the previous mark (or at the start).
func (p *phaseTimer) mark(name string) {
	now := time.Now()
	p.ps = append(p.ps, phaseSec{name, now.Sub(p.last).Seconds()})
	p.last = now
}

func (p *phaseTimer) list() []phaseSec { return append([]phaseSec(nil), p.ps...) }

// phasesString: "git=0.1 chaos=0.2 …", parts under 0.05 s left out.
func phasesString(ps []phaseSec) string {
	var b []string
	for _, x := range ps {
		if x.Sec >= 0.05 {
			b = append(b, fmt.Sprintf("%s=%.1f", x.Name, x.Sec))
		}
	}
	if len(b) == 0 {
		return "-"
	}
	return strings.Join(b, " ")
}
