// Package diffdx: differential diagnosis without a model. For one domain, a tree lists the candidate causes; each
// candidate has the findings that evoke it and the checks that rule it out (event reasons, error texts, object fields,
// platform facts). The platform evaluates every tree over the observed Facts; a tree concludes only when exactly one
// candidate stays in and its culprit object is unique. Otherwise it abstains and the normal path (the AI when one is
// configured, else report-only) takes over. Trees are data (YAML, trees/*.yaml), conditions are expr-lang
// expressions over Facts; nothing here calls a model.
//
// Borrowed shape: findings linked to candidate diseases with evoking and excluding findings (INTERNIST-1 / QMR), one
// analyzer per resource kind (k8sgpt), and the order of the usual Kubernetes troubleshooting flowcharts (Pending →
// scheduler reason; not started → image / runtime; running but not ready → probes / Service).
package diffdx

import (
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/vm"
	"gopkg.in/yaml.v3"
)

//go:embed trees/*.yaml
var builtin embed.FS

// Tree: the differential of one domain (one YAML file).
type Tree struct {
	// Knowledge: the tree's knowledge/v1 envelope (id diffdx:<tree>, kind tree); nil = active, version 1, by a human.
	// Not evaluated, and not part of the pinned body (trees_pin_test.go).
	Knowledge *contract.KnowledgeEnvelope `yaml:"knowledge,omitempty"`
	Version   int                         `yaml:"version"`
	Name      string                      `yaml:"tree"`
	Domain    string                      `yaml:"domain"`
	// When: the entry condition (the findings that open this differential at all); "" = always.
	When       string      `yaml:"when"`
	Candidates []Candidate `yaml:"candidates"`

	when *vm.Program
	file string
}

// Candidate: one candidate cause.
type Candidate struct {
	ID       string `yaml:"id"`
	Category string `yaml:"category"` // the conclusion's category (the platform's vocabulary)
	Where    string `yaml:"where"`    // the place (decide.Where); "" = the category's own
	// Culprit: an expression giving the culprit object "<Kind>/<namespace>/<name>"; "" result = not unique → abstain.
	Culprit string `yaml:"culprit"`
	// Act: the action hint for decide: report (a human acts; nothing to build) or decide (the conclusion may go through
	// decide like a manual rule's when the operator allows the differential to act). Default report.
	Act   string            `yaml:"act"`
	Cause map[string]string `yaml:"cause"` // zh / ja / en
	// Evoke: every expression must hold for the candidate to be in.
	Evoke []string `yaml:"evoke"`
	// RuleOut: any check that holds rules the candidate out.
	RuleOut []Check `yaml:"rule_out"`

	evoke   []*vm.Program
	culprit *vm.Program
}

// Check: one rule-out check: if If holds, the candidate is out, because By.
type Check struct {
	By string `yaml:"by"`
	If string `yaml:"if"`

	prog *vm.Program
}

// Set: the trees in use.
type Set struct {
	Trees []*Tree
}

// File: where the tree was loaded from ("builtin:<name>.yaml" for the embedded trees; "" for Parse).
func (t *Tree) File() string { return t.file }

// Acts.
const (
	ActReport = "report"
	ActDecide = "decide"
)

// LoadBuiltin: the trees shipped with the platform (trees/*.yaml, embedded).
func LoadBuiltin() (*Set, error) {
	sub, err := fs.Sub(builtin, "trees")
	if err != nil {
		return nil, err
	}
	return loadFS(sub, "builtin:")
}

// LoadDir: the trees of a directory (*.yaml).
func LoadDir(dir string) (*Set, error) {
	return loadFS(os.DirFS(dir), dir+string(filepath.Separator))
}

func loadFS(fsys fs.FS, prefix string) (*Set, error) {
	names, err := fs.Glob(fsys, "*.yaml")
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	if len(names) == 0 {
		return nil, fmt.Errorf("diffdx: no trees in %s", prefix)
	}
	s := &Set{}
	seen := map[string]string{}
	for _, n := range names {
		b, err := fs.ReadFile(fsys, n)
		if err != nil {
			return nil, err
		}
		t, err := Parse(b)
		if err != nil {
			return nil, fmt.Errorf("%s%s: %w", prefix, n, err)
		}
		t.file = prefix + n
		if f, dup := seen[t.Name]; dup {
			return nil, fmt.Errorf("%s: tree %q already in %s", t.file, t.Name, f)
		}
		seen[t.Name] = t.file
		s.Trees = append(s.Trees, t)
	}
	return s, nil
}

func compileBool(src string) (*vm.Program, error) {
	return expr.Compile(src, expr.Env(Facts{}), expr.AsBool())
}

// Parse reads and compiles one tree.
func Parse(b []byte) (*Tree, error) {
	var t Tree
	dec := yaml.NewDecoder(strings.NewReader(string(b)))
	dec.KnownFields(true)
	if err := dec.Decode(&t); err != nil {
		return nil, err
	}
	if t.Version != 1 {
		return nil, fmt.Errorf("version %d: want 1", t.Version)
	}
	if t.Name == "" || len(t.Candidates) == 0 {
		return nil, errors.New("a tree needs a name (tree:) and candidates")
	}
	if t.Knowledge != nil {
		if err := t.Knowledge.Check(contract.KnowledgeTree, RulePrefix+t.Name); err != nil {
			return nil, err
		}
	}
	var err error
	if strings.TrimSpace(t.When) != "" {
		if t.when, err = compileBool(t.When); err != nil {
			return nil, fmt.Errorf("when: %w", err)
		}
	}
	ids := map[string]bool{}
	for i := range t.Candidates {
		c := &t.Candidates[i]
		if c.ID == "" || ids[c.ID] {
			return nil, fmt.Errorf("candidate %d: empty or repeated id %q", i, c.ID)
		}
		ids[c.ID] = true
		if c.Category == "" || c.Culprit == "" || len(c.Evoke) == 0 {
			return nil, fmt.Errorf("candidate %s: category, culprit and evoke are required", c.ID)
		}
		for _, l := range []string{"zh", "ja", "en"} {
			if strings.TrimSpace(c.Cause[l]) == "" {
				return nil, fmt.Errorf("candidate %s: cause.%s missing", c.ID, l)
			}
		}
		switch c.Act {
		case "":
			c.Act = ActReport
		case ActReport, ActDecide:
		default:
			return nil, fmt.Errorf("candidate %s: act %q: report | decide", c.ID, c.Act)
		}
		for j, e := range c.Evoke {
			p, err := compileBool(e)
			if err != nil {
				return nil, fmt.Errorf("candidate %s evoke %d: %w", c.ID, j, err)
			}
			c.evoke = append(c.evoke, p)
		}
		for j := range c.RuleOut {
			r := &c.RuleOut[j]
			if r.By == "" {
				return nil, fmt.Errorf("candidate %s rule_out %d: by is required", c.ID, j)
			}
			if r.prog, err = compileBool(r.If); err != nil {
				return nil, fmt.Errorf("candidate %s rule_out %q: %w", c.ID, r.By, err)
			}
		}
		if c.culprit, err = expr.Compile(c.Culprit, expr.Env(Facts{}), expr.AsKind(reflect.String)); err != nil {
			return nil, fmt.Errorf("candidate %s culprit: %w", c.ID, err)
		}
	}
	return &t, nil
}

// Conclusion: what a tree named.
type Conclusion struct {
	Tree, Candidate string
	Category, Where string
	Culprit         string
	Act             string
	Cause           map[string]string
}

// Outcome of one tree.
type Outcome struct {
	Tree string `json:"tree"`
	// Entered: the entry condition held.
	Entered bool `json:"entered"`
	// In: the candidates that stayed in; Out: candidate → why it is out ("not evoked" or the rule-out's by).
	In  []string          `json:"in,omitempty"`
	Out map[string]string `json:"out,omitempty"`
	// Concluded: exactly one candidate in, with a unique culprit.
	Concluded *Conclusion `json:"concluded,omitempty"`
	Abstain   string      `json:"abstain,omitempty"`
	Error     string      `json:"error,omitempty"`
}

// Result of the whole set: one conclusion, or an abstention with the reasons.
type Result struct {
	Conclusion *Conclusion `json:"conclusion,omitempty"`
	// Confidence: 1 when every entered tree agrees on the conclusion and no tree errored; a conclusion is never named
	// below it (no partial confidence: the differential either separates or abstains).
	Confidence float64   `json:"confidence"`
	Reasons    []string  `json:"reasons,omitempty"`
	Abstain    string    `json:"abstain,omitempty"`
	Trees      []Outcome `json:"trees,omitempty"`
}

// Evaluate runs every tree over f. Deterministic. A tree whose expressions fail to run abstains (the error is kept).
func (s *Set) Evaluate(f Facts) Result {
	var r Result
	var concluded []*Conclusion
	for _, t := range s.Trees {
		o := t.eval(f)
		r.Trees = append(r.Trees, o)
		if o.Error != "" {
			r.Reasons = append(r.Reasons, fmt.Sprintf("%s: error %s", t.Name, o.Error))
		}
		if !o.Entered {
			continue
		}
		if o.Concluded != nil {
			concluded = append(concluded, o.Concluded)
			r.Reasons = append(r.Reasons, fmt.Sprintf("%s → %s (%s); ruled out: %s", t.Name, o.Concluded.Candidate, o.Concluded.Culprit, outList(o.Out)))
		} else {
			r.Reasons = append(r.Reasons, fmt.Sprintf("%s: abstain (%s)", t.Name, o.Abstain))
		}
	}
	errored := false
	for _, o := range r.Trees {
		errored = errored || o.Error != ""
	}
	switch {
	case len(concluded) == 0:
		r.Abstain = "no tree separated one candidate"
	case errored:
		r.Abstain = "a tree failed to evaluate"
	default:
		first := concluded[0]
		for _, c := range concluded[1:] {
			if c.Category != first.Category || c.Culprit != first.Culprit || c.Where != first.Where {
				r.Abstain = fmt.Sprintf("trees disagree: %s/%s vs %s/%s", first.Tree, first.Candidate, c.Tree, c.Candidate)
				return r
			}
		}
		r.Conclusion, r.Confidence = first, 1
	}
	return r
}

func outList(m map[string]string) string {
	if len(m) == 0 {
		return "-"
	}
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	var ps []string
	for _, k := range ks {
		if m[k] == notEvoked {
			continue
		}
		ps = append(ps, k+" ← "+m[k])
	}
	if len(ps) == 0 {
		return "-"
	}
	return strings.Join(ps, "; ")
}

const notEvoked = "not evoked"

func runBool(p *vm.Program, f Facts) (bool, error) {
	out, err := expr.Run(p, f)
	if err != nil {
		return false, err
	}
	b, _ := out.(bool)
	return b, nil
}

func (t *Tree) eval(f Facts) (o Outcome) {
	o.Tree = t.Name
	defer func() {
		if p := recover(); p != nil {
			o.Concluded, o.Error, o.Abstain = nil, fmt.Sprint(p), "error"
		}
	}()
	if t.when != nil {
		ok, err := runBool(t.when, f)
		if err != nil {
			o.Error = "when: " + err.Error()
			return o
		}
		if !ok {
			return o
		}
	}
	o.Entered = true
	o.Out = map[string]string{}
	var in []*Candidate
	for i := range t.Candidates {
		c := &t.Candidates[i]
		evoked := true
		for _, p := range c.evoke {
			ok, err := runBool(p, f)
			if err != nil {
				o.Error = c.ID + " evoke: " + err.Error()
				return o
			}
			if !ok {
				evoked = false
				break
			}
		}
		if !evoked {
			o.Out[c.ID] = notEvoked
			continue
		}
		out := ""
		for _, r := range c.RuleOut {
			ok, err := runBool(r.prog, f)
			if err != nil {
				o.Error = c.ID + " rule_out: " + err.Error()
				return o
			}
			if ok {
				out = r.By
				break
			}
		}
		if out != "" {
			o.Out[c.ID] = out
			continue
		}
		in = append(in, c)
		o.In = append(o.In, c.ID)
	}
	switch len(in) {
	case 0:
		o.Abstain = "no candidate fits"
		return o
	case 1:
	default:
		o.Abstain = "not separated: " + strings.Join(o.In, ", ")
		return o
	}
	c := in[0]
	v, err := expr.Run(c.culprit, f)
	if err != nil {
		o.Error = c.ID + " culprit: " + err.Error()
		return o
	}
	culprit, _ := v.(string)
	if culprit == "" {
		o.Abstain = c.ID + ": culprit object not unique"
		return o
	}
	o.Concluded = &Conclusion{Tree: t.Name, Candidate: c.ID, Category: c.Category, Where: c.Where, Culprit: culprit, Act: c.Act, Cause: c.Cause}
	return o
}
