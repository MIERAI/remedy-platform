package server

// Glue of the intake's re-flap merge and storm batching (A5 intake design v0.1 §2.1–§2.2, steps 4 and 5): the config
// (intake.merge, intake.storm; both default off) → one cascade.Policy for the loop's life (Deps.Admission; the storm
// keeps state between rounds), the webhook's inbox merge, and the operator's lines and metrics. Not the kernel: the
// loop sees only admission.Policy and Accept.

import (
	"context"
	"fmt"
	"time"

	"github.com/MIERAI/remedy-platform/internal/cascade"
	"github.com/MIERAI/remedy-platform/internal/contract"
)

// IntakeMergeConfig: remedy.yaml `intake.merge:` (the block on = the switch on).
type IntakeMergeConfig struct {
	// ReflapWindow: an alert that fires again within this of its previous incident's end borrows that incident's
	// diagnosis when it had no fix (default 15m).
	ReflapWindow Duration `yaml:"reflap_window,omitempty"`
}

// IntakeStormConfig: remedy.yaml `intake.storm:` (the block on = the switch on). Zero fields: the defaults of
// cascade.StormOptions (threshold 20, window 2m, collect 30s, max_per_round 10, quiet 10m).
type IntakeStormConfig struct {
	Threshold   int      `yaml:"threshold,omitempty"`
	Window      Duration `yaml:"window,omitempty"`
	Collect     Duration `yaml:"collect,omitempty"`
	MaxPerRound int      `yaml:"max_per_round,omitempty"`
	Quiet       Duration `yaml:"quiet,omitempty"`
}

const defaultReflapWindow = 15 * time.Minute

func (c *Config) checkIntakeBatching() error {
	if m := c.Intake.Merge; m != nil && m.ReflapWindow < 0 {
		return fmt.Errorf("intake.merge.reflap_window must be ≥ 0")
	}
	if s := c.Intake.Storm; s != nil && (s.Threshold < 0 || s.Window < 0 || s.Collect < 0 || s.MaxPerRound < 0 || s.Quiet < 0) {
		return fmt.Errorf("intake.storm: values must be ≥ 0 (0 = default)")
	}
	return nil
}

// batchingPolicy: the admission policy of the options with the re-flap merge and the storm (nil when both are off:
// the loop builds its default policy per round, as before).
func (c *Config) batchingPolicy(o Options) *cascade.Policy {
	m, s := c.Intake.Merge, c.Intake.Storm
	if m == nil && s == nil {
		return nil
	}
	p := &cascade.Policy{Cascade: o.Cascade, Settle: o.Settle, ReportOnly: o.ReportOnly}
	if m != nil {
		if p.Reflap = time.Duration(m.ReflapWindow); p.Reflap == 0 {
			p.Reflap = defaultReflapWindow
		}
	}
	if s != nil {
		p.Storm = cascade.NewStorm(cascade.StormOptions{Threshold: s.Threshold, Window: time.Duration(s.Window),
			Collect: time.Duration(s.Collect), MaxPerRound: s.MaxPerRound, Quiet: time.Duration(s.Quiet)})
	}
	return p
}

// AcceptMerged: Accept with the storm's inbox merge (a repeated delivery of an alert already waiting in the inbox is
// dropped; cascade.Storm.MergeInbox). A delivery racing between the merge and Accept is kept: intake skips it, as it
// would without the merge.
func (s *Server) AcceptMerged(st *cascade.Storm) func(context.Context, []contract.Symptom) error {
	return func(ctx context.Context, ss []contract.Symptom) error {
		s.mu.Lock()
		ss = st.MergeInbox(s.in, ss)
		s.mu.Unlock()
		if len(ss) == 0 {
			return nil
		}
		return s.Accept(ctx, ss)
	}
}
