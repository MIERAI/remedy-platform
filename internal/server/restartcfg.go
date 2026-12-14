package server

// Configuration of the restart limits (restart.go, design §6.31). Not the kernel: the kernel takes decide.RepeatLimit
// and supervise.Intensity.

import (
	"fmt"
	"time"

	"github.com/MIERAI/remedy-platform/internal/decide"
	"github.com/MIERAI/remedy-platform/internal/supervise"
)

// RestartLimitConfig: remedy.yaml restart_limit (nil / a part left out = off, as before).
//
//	restart_limit:
//	  repeat: {limit: 2, window: 30m, actions: {gitops/resync: {limit: 2, window: 2h}}}
//	  intensity: {limit: 3, window: 30m, backoff: 10m}
type RestartLimitConfig struct {
	// Repeat: the same action on the same object proposed Limit times within Window (across incidents) is not proposed
	// again: the diagnosis escalates to its mitigation, else to report only for a human.
	Repeat *RepeatConfig `yaml:"repeat,omitempty"`
	// Intensity: a plugin call that panicked or timed out Limit times within Window is not made for Backoff after its last
	// fault; an incident whose steps did is handed to a human.
	Intensity *IntensityConfig `yaml:"intensity,omitempty"`
}

// RepeatConfig: restart_limit.repeat.
type RepeatConfig struct {
	Limit   int                    `yaml:"limit"`
	Window  Duration               `yaml:"window"`
	Actions map[string]RepeatBound `yaml:"actions,omitempty"`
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
	}
	if i := rl.Intensity; i != nil && (i.Limit < 1 || i.Window <= 0 || i.Backoff <= 0) {
		return fmt.Errorf("restart_limit.intensity: limit ≥ 1, window > 0 and backoff > 0")
	}
	return nil
}

// repeatLimit: the configured repeat-fix limit (nil = off).
func (c *Config) repeatLimit() *decide.RepeatLimit {
	if c.RestartLimit == nil || c.RestartLimit.Repeat == nil {
		return nil
	}
	r := c.RestartLimit.Repeat
	out := &decide.RepeatLimit{Limit: r.Limit, Window: time.Duration(r.Window)}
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
