package server

import (
	"fmt"
	"log/slog"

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
		src = "builtin:domain_lookalike.yaml"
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

// KnowledgeConfig: remedy.yaml knowledge — the runtime status of the knowledge entries (architecture v2 A4 step 5,
// design §7.6). Shadow (switch knowledge.shadow, default off): a model-free conclusion (the rules, the model-free
// stages) whose entry is shadow becomes an abstention and the conclusion it would have given is traced (event shadow);
// one whose entry is demoted becomes an abstention, nothing traced. Off: every conclusion stands, as before.
// Overrides: a file (knowledge.LoadOverrides) that lowers the status of entries without editing their files (a lab
// shadows or demotes a product rule); an unknown id or a raised status refuses the config.
//
//	knowledge: {shadow: true, overrides: knowledge-overrides.yaml}
type KnowledgeConfig struct {
	Shadow    bool   `yaml:"shadow"`
	Overrides string `yaml:"overrides,omitempty"`

	overrides []knowledge.Override // loaded and checked by checkKnowledge
}

// checkKnowledge: the override file loads and every line names an entry of this configuration (Knowledge) and only
// lowers its status.
func (c *Config) checkKnowledge() error {
	k := c.KnowledgeCfg
	if k == nil || k.Overrides == "" {
		return nil
	}
	ovs, err := knowledge.LoadOverrides(c.Path(k.Overrides))
	if err != nil {
		return fmt.Errorf("knowledge.overrides: %w", err)
	}
	set, err := c.Knowledge()
	if err != nil {
		return fmt.Errorf("knowledge.overrides: %w", err)
	}
	if err := set.Apply(ovs, true); err != nil {
		return fmt.Errorf("knowledge.overrides: %w", err)
	}
	k.overrides = ovs
	return nil
}

// entryStatus: the pipeline's status hook (pipeline.Options.Status) over the engine's entries with the overrides
// applied; nil when knowledge.shadow is off or there are no entries.
func (c *Config) entryStatus(set *knowledge.Set) func(contract.Diagnosis) (string, string) {
	k := c.KnowledgeCfg
	if k == nil || !k.Shadow || set == nil {
		return nil
	}
	if err := set.Apply(k.overrides, false); err != nil { // checked at load against the full set
		slog.Warn("knowledge.overrides", "err", err)
	}
	return set.StatusOf
}
