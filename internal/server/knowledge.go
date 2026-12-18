package server

import (
	"errors"
	"fmt"
	"log/slog"

	"github.com/MIERAI/remedy-platform/eval/discriminate"
	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/diagnose"
	"github.com/MIERAI/remedy-platform/internal/diffdx"
	"github.com/MIERAI/remedy-platform/internal/knowledge"
	"github.com/MIERAI/remedy-platform/internal/rule"
	"github.com/MIERAI/remedy-platform/internal/trace"
)

// Knowledge: the knowledge entries this configuration points at (architecture v2 A4, step 1: a read-only view, design
// §7.6): the rules of the rules: directories, the differential trees (differential.trees, else the built-in ones) and
// the look-alike checklist (domain.checklist, else the built-in copy). Trees and the checklist are listed whether or
// not differential / domain diagnosis is on. Nothing in diagnosis reads this.
func (c *Config) Knowledge() (*knowledge.Set, error) {
	trees, checklist := "", ""
	if d := c.Differential; d != nil && d.Trees != "" {
		trees = c.Path(d.Trees)
	}
	if d := c.Domain; d != nil && d.Checklist != "" {
		checklist = c.Path(d.Checklist)
	}
	return LoadKnowledge(c.Rules, trees, checklist)
}

// LoadKnowledge: the entries of the given rule directories, tree directory ("" = the built-in trees) and checklist file
// ("" = the built-in copy), loaded with the same loaders the platform diagnoses with.
func LoadKnowledge(ruleDirs []string, trees, checklist string) (*knowledge.Set, error) {
	var all []*rule.Compiled
	for _, dir := range ruleDirs {
		set, err := rule.LoadDir(dir)
		if err != nil {
			return nil, err
		}
		all = append(all, set.Rules...)
	}
	rs, err := rule.NewSet(all)
	if err != nil {
		return nil, err
	}
	var ts *diffdx.Set
	if trees == "" {
		ts, err = diffdx.LoadBuiltin()
	} else {
		ts, err = diffdx.LoadDir(trees)
	}
	if err != nil {
		return nil, err
	}
	var chk *ai.Discrimination
	src := checklist
	if checklist == "" {
		chk, err = ai.ParseDiscrimination(builtinChecklist)
		src = "builtin:" + discriminate.LookalikeName
	} else {
		chk, err = ai.LoadDiscrimination(checklist)
	}
	if err != nil {
		return nil, err
	}
	var entries []knowledge.Entry
	entries = append(entries, knowledge.FromRules(rs)...)
	entries = append(entries, knowledge.FromTrees(ts)...)
	entries = append(entries, knowledge.FromChecklist(chk, src)...)
	return knowledge.NewSet(entries)
}

// entrySet: the knowledge entries the engine concludes with — its rules, and the differential trees when that stage is
// on (the same ids remedy knowledge list prints). nil when they do not form a set (then no diagnosis carries an entry).
func (c *Config) entrySet(eng *diagnose.Engine) *knowledge.Set {
	es := knowledge.FromRules(eng.Rules)
	if c.differentialOn() {
		if ts, err := c.differentialTrees(); err == nil {
			es = append(es, knowledge.FromTrees(ts)...)
		}
	}
	set, err := knowledge.NewSet(es)
	if err != nil {
		return nil
	}
	return set
}

// stageEntries: a model-free stage whose conclusions carry their entry (so the trace's stage event records it).
func stageEntries(f trace.StageFunc, set *knowledge.Set) trace.StageFunc {
	return func(s contract.Symptom) (contract.Diagnosis, bool) {
		d, ok := f(s)
		if ok {
			d.Entry = set.EntryOf(d)
		}
		return d, ok
	}
}

// KnowledgeRuntimeConfig: remedy.yaml knowledge_runtime — the runtime status of the knowledge entries (architecture v2
// A4 step 5, design §7.6). Shadow (switch knowledge_runtime.shadow, default off): the rule stage and the differential
// stage choose only among active entries, as if the others were not loaded. A shadow entry is still evaluated: when
// it would have concluded (a rule above the chosen one, the shadow trees on their own) its conclusion goes on the
// diagnosis and outcome (shadow) and into the trace; it never concludes. A demoted entry is not evaluated. The
// kernel's pipeline turns any non-active conclusion that still reaches it into an abstention (backstop). Off: every
// conclusion stands, as before. Overrides: a file (knowledge.LoadOverrides) that lowers the status of entries without
// editing their files (a lab shadows or demotes a product rule); an unknown id or a raised status refuses the config.
//
//	knowledge_runtime: {shadow: true, overrides: knowledge-overrides.yaml}
type KnowledgeRuntimeConfig struct {
	Shadow    bool   `yaml:"shadow"`
	Overrides string `yaml:"overrides,omitempty"`

	overrides []knowledge.Override // loaded and checked by checkKnowledge
}

// checkKnowledge: with the switch on or overrides given, this configuration's entries (Knowledge) form a set; the
// override file loads and every line names one of them and only lowers its status.
func (c *Config) checkKnowledge() error {
	k := c.KnowledgeRuntime
	if k == nil || (!k.Shadow && k.Overrides == "") {
		return nil
	}
	set, err := c.Knowledge() // the entries must form a set: refused here rather than failing closed at run time
	if err != nil {
		return fmt.Errorf("knowledge_runtime: %w", err)
	}
	if k.Overrides == "" {
		return nil
	}
	ovs, err := knowledge.LoadOverrides(c.Path(k.Overrides))
	if err != nil {
		return fmt.Errorf("knowledge_runtime.overrides: %w", err)
	}
	if err := set.Apply(ovs, true); err != nil {
		return fmt.Errorf("knowledge_runtime.overrides: %w", err)
	}
	if _, on := c.DormantPolicy(); on { // a demotion names its stand-in (design §7.6「休眠与唤醒」)
		if err := knowledge.CheckReplacements(ovs, set); err != nil {
			return fmt.Errorf("knowledge_runtime.overrides: %w", err)
		}
	}
	k.overrides = ovs
	return nil
}

// KnowledgeNow: the entries (Knowledge) with the override file applied — the statuses the platform runs with.
func (c *Config) KnowledgeNow() (*knowledge.Set, error) {
	set, err := c.Knowledge()
	if err != nil {
		return nil, err
	}
	if k := c.KnowledgeRuntime; k != nil && k.Overrides != "" {
		ovs, err := knowledge.LoadOverrides(c.Path(k.Overrides))
		if err != nil {
			return nil, err
		}
		if err := set.Apply(ovs, true); err != nil {
			return nil, err
		}
	}
	return set, nil
}

// treesByStatus: the differential trees split by their entries' status (overrides applied): the active ones, the
// shadow ones (nil when none) and the entries. Demoted trees are in neither: as if not loaded. Off: set, nil, nil.
// Entries that do not form a set, or overrides that do not apply: nil, nil, nil (fail closed: no tree concludes).
func (c *Config) treesByStatus(set *diffdx.Set) (active, shadow *diffdx.Set, entries *knowledge.Set) {
	k := c.KnowledgeRuntime
	if k == nil || !k.Shadow {
		return set, nil, nil
	}
	entries, err := knowledge.NewSet(knowledge.FromTrees(set))
	if err == nil {
		err = entries.Apply(k.overrides, false)
	}
	if err != nil { // checked at load; should it fail now: fail closed, no tree concludes
		slog.Warn("knowledge_runtime: trees, none concludes", "err", err)
		return nil, nil, nil
	}
	active, shadow = &diffdx.Set{}, &diffdx.Set{}
	for _, t := range set.Trees {
		e, _ := entries.Get(knowledge.PrefixTree + t.Name)
		switch e.Status {
		case knowledge.StatusShadow:
			shadow.Trees = append(shadow.Trees, t)
		case knowledge.StatusDemoted:
		default:
			active.Trees = append(active.Trees, t)
		}
	}
	if len(shadow.Trees) == 0 {
		shadow = nil
	}
	return active, shadow, entries
}

// entryStatus: the pipeline's status hook (pipeline.Options.Status) over the engine's entries with the overrides
// applied; nil when knowledge_runtime.shadow is off; failClosed when the entries are unavailable.
func (c *Config) entryStatus(set *knowledge.Set) func(contract.Diagnosis) (string, string) {
	k := c.KnowledgeRuntime
	if k == nil || !k.Shadow {
		return nil
	}
	err := errors.New("the engine's entries do not form a set")
	if set != nil {
		err = set.Apply(k.overrides, false)
	}
	if err != nil { // checked at load; should it fail now: fail closed, every model-free conclusion abstains
		slog.Warn("knowledge_runtime: entries unavailable, model-free stages abstain", "err", err)
		return failClosed
	}
	return set.StatusOf
}

// failClosed: the status hook when the entries are unavailable: every entry is demoted (no rule is evaluated, every
// model-free conclusion is an abstention).
func failClosed(d contract.Diagnosis) (string, string) {
	return d.Rule + " (knowledge_runtime: entries unavailable)", knowledge.StatusDemoted
}
