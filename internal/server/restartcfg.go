package server

// Configuration of the restart limits (restart.go, design §6.31). Not the kernel: the kernel takes decide.RepeatLimit
// and supervise.Intensity.

import (
	"fmt"
	"slices"
	"time"

	"github.com/MIERAI/remedy-platform/internal/decide"
	"github.com/MIERAI/remedy-platform/internal/supervise"
)

// RestartLimitConfig: remedy.yaml restart_limit (nil / a part left out = off, as before).
//
//	restart_limit:
//	  repeat: {limit: 2, window: 30m, actions: {gitops/resync: {limit: 2, window: 2h}}, ladder: [mitigation, human]}
//	  storm: {limit: 3, window: 30m}
//	  intensity: {limit: 3, window: 30m, backoff: 10m}
type RestartLimitConfig struct {
	// Repeat: the same action on the same object proposed Limit times within Window (across incidents) is not proposed
	// again: the diagnosis escalates to its mitigation, else to report only for a human.
	Repeat *RepeatConfig `yaml:"repeat,omitempty"`
	// Storm: PRs opened in one namespace within Window, any action on any object (the supervisor's restart intensity
	// over all its children); at Limit nothing more is proposed there: report only, for a human.
	Storm *RepeatBound `yaml:"storm,omitempty"`
	// Intensity: a plugin call that panicked or timed out Limit times within Window is not made for Backoff after its last
	// fault; an incident whose steps did is handed to a human.
	Intensity *IntensityConfig `yaml:"intensity,omitempty"`
}

// RepeatConfig: restart_limit.repeat.
type RepeatConfig struct {
	Limit   int                    `yaml:"limit"`
	Window  Duration               `yaml:"window"`
	Actions map[string]RepeatBound `yaml:"actions,omitempty"`
	// Ladder: the rungs after a root fix at its limit: [mitigation, human] (left out: the same) or [human] (no
	// mitigation rung).
	Ladder []string `yaml:"ladder,omitempty"`
}

// RepeatBound: one action's bounds (<plugin>/<op>).
type RepeatBound struct {
	Limit  int      `yaml:"limit"`
	Window Duration `yaml:"window"`
}

// IntensityConfig: restart_limit.intensity.
type IntensityConfig struct {
	Limit   int      `yaml:"limit"`
	Window  Duration `yaml:"window"`
	Backoff Duration `yaml:"backoff"`
}

func (c *Config) checkRestartLimit() error {
	rl := c.RestartLimit
	if rl == nil {
		return nil
	}
	if r := rl.Repeat; r != nil {
		if r.Limit < 1 || r.Window <= 0 {
			return fmt.Errorf("restart_limit.repeat: limit ≥ 1 and window > 0")
		}
		for a, b := range r.Actions {
			if b.Limit < 1 || b.Window <= 0 {
				return fmt.Errorf("restart_limit.repeat.actions[%s]: limit ≥ 1 and window > 0", a)
			}
		}
		if l := r.Ladder; len(l) > 0 && !slices.Equal(l, []string{decide.RungMitigation, decide.RungHuman}) &&
			!slices.Equal(l, []string{decide.RungHuman}) {
			return fmt.Errorf("restart_limit.repeat.ladder %v: want [mitigation, human] or [human]", l)
		}
	}
	if b := rl.Storm; b != nil && (b.Limit < 1 || b.Window <= 0) {
		return fmt.Errorf("restart_limit.storm: limit ≥ 1 and window > 0")
	}
	if i := rl.Intensity; i != nil && (i.Limit < 1 || i.Window <= 0 || i.Backoff <= 0) {
		return fmt.Errorf("restart_limit.intensity: limit ≥ 1, window > 0 and backoff > 0")
	}
	return nil
}

// repeatLimit: the configured repeat-fix limit and storm bound (nil = both off; the storm alone has Limit 0).
func (c *Config) repeatLimit() *decide.RepeatLimit {
	if c.RestartLimit == nil || (c.RestartLimit.Repeat == nil && c.RestartLimit.Storm == nil) {
		return nil
	}
	out := &decide.RepeatLimit{}
	if b := c.RestartLimit.Storm; b != nil {
		out.Storm = decide.RepeatBound{Limit: b.Limit, Window: time.Duration(b.Window)}
	}
	r := c.RestartLimit.Repeat
	if r == nil {
		return out
	}
	out.Limit, out.Window, out.Ladder = r.Limit, time.Duration(r.Window), r.Ladder
	if len(r.Actions) > 0 {
		out.Actions = map[string]decide.RepeatBound{}
		for a, b := range r.Actions {
			out.Actions[a] = decide.RepeatBound{Limit: b.Limit, Window: time.Duration(b.Window)}
		}
	}
	return out
}

// intensity: the configured restart intensity (ok false = off: the process's setting is left alone).
func (c *Config) intensity() (supervise.Intensity, bool) {
	if c.RestartLimit == nil || c.RestartLimit.Intensity == nil {
		return supervise.Intensity{}, false
	}
	i := c.RestartLimit.Intensity
	return supervise.Intensity{Limit: i.Limit, Window: time.Duration(i.Window), Backoff: time.Duration(i.Backoff)}, true
}
