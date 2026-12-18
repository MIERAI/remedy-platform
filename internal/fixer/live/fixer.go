package live

import (
	"context"
	"errors"
	"sync"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// ProposalField: the field the proposer puts the proposal id in (propose.ProposalField; not imported: propose
// imports this package).
const ProposalField = "remedy_proposal"

// Fixer: port.Fixer for the plugin "live" (Exec: the structured ops; Free: the free repair session), every other
// plugin goes to Inner. A nil Exec / Free refuses its ops.
type Fixer struct {
	Inner port.Fixer
	Exec  *Executor
	Free  *Free

	mu     sync.Mutex
	checks map[string]*contract.VerifyCheck
}

var _ port.Fixer = (*Fixer)(nil)

// Capabilities implements port.Fixer.
func (f *Fixer) Capabilities(ctx context.Context, plugin string) ([]string, error) {
	if plugin == Plugin {
		return Ops(), nil
	}
	if f.Inner == nil {
		return nil, errors.New("live: no plugin client for " + plugin)
	}
	return f.Inner.Capabilities(ctx, plugin)
}

// Apply implements port.Fixer. The workdir is not used by the live ops.
func (f *Fixer) Apply(ctx context.Context, plugin, workdir string, target contract.Target, change contract.FixSpec) (contract.PluginResponse, error) {
	if plugin != Plugin {
		if f.Inner == nil {
			return contract.PluginResponse{}, errors.New("live: no plugin client for " + plugin)
		}
		return f.Inner.Apply(ctx, plugin, workdir, target, change)
	}
	proposal := str(change.Fields, ProposalField)
	refuse := func(why string) (contract.PluginResponse, error) {
		return contract.PluginResponse{Schema: contract.SchemaPlugin, Error: why}, nil
	}
	if change.Op == OpFree {
		if f.Free == nil {
			return refuse("free repair is not enabled (free_repair)")
		}
		resp, res, err := f.Free.Run(ctx, change, proposal)
		if err == nil && res.Check != nil {
			f.mu.Lock()
			if f.checks == nil {
				f.checks = map[string]*contract.VerifyCheck{}
			}
			f.checks[proposal] = res.Check
			f.mu.Unlock()
		}
		return resp, err
	}
	if f.Exec == nil {
		return refuse("live ops are not enabled (live_actions)")
	}
	return f.Exec.Apply(ctx, change, proposal)
}

// Check: the cause check a free session named for the proposal when it ended (nil = none); asked once, then forgotten.
func (f *Fixer) Check(proposal string) *contract.VerifyCheck {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.checks[proposal]
	delete(f.checks, proposal)
	return c
}
