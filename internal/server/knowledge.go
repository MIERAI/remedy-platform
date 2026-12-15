package server

import (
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
