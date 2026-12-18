// Package learn: experience migration from AI to rules (design §4.3, milestone M4).
//
// A category that the AI diagnosed correctly (human label "correct") at least MinCases times and that
// no existing rule covers gets a rule drafted by the strong model from those cases. The platform —
// not the model — validates the draft mechanically:
//
//  1. it parses and compiles as rule/v1 (internal/rule), its category is in the vocabulary with the
//     table's layer, and its fix (if any) passes the AI fix-op allowlist;
//  2. replayed through diagnose.Engine against each incident's bundle source, it matches ALL of its
//     cases with the right category and NONE of the other cases in the ledger (false-positive check
//     across the whole case set);
//  3. the rule-replay cases it ships with pass diagnose.RunCase offline.
//
// A draft that fails is sent back once or twice with the validation table; one that passes is written
// with its cases onto a branch of the ledger repo and proposed as a PR through a Proposer (a forge).
// Nothing is ever merged here: a human reviews the rule.
//
// VerifiedOnly (off by default): a case counts only if the fix verifiably removed the cause — the outcome is
// resolved and its cause check held (contract.VerifiedCause). A resolution on the alert alone, or one that rests
// on the fix having replaced the pods (Cure rollout), may be a wrong diagnosis whose symptom went away anyway; drafting
// rules from such cases would turn a lucky success into a rule (self-improving agents amplify exactly these
// over-credited episodes).
//
// Evidence (Config.Evidence): bundle queries by default; EvidenceSymptom limits a draft to the platform's facts on the
// recorded symptom and validates it on the ledger's cases (facts.go).
package learn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/diagnose"
	"github.com/MIERAI/remedy-platform/internal/knowledge"
	"github.com/MIERAI/remedy-platform/internal/ledger"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/rule"
	"github.com/MIERAI/remedy-platform/internal/source/bundle"
)

// Proposer: where a validated rule goes. ForgeProposer opens a PR on the ledger repo through any
// port.Forge (internal/forge/localgit today, a GitHub forge later).
type Proposer interface {
	Propose(ctx context.Context, branch, title, body string, files map[string][]byte) (port.PR, error)
}

// ForgeProposer: a Proposer over port.Forge.
type ForgeProposer struct {
	Forge port.Forge
	Repo  string
}

func (p ForgeProposer) Propose(ctx context.Context, branch, title, body string, files map[string][]byte) (port.PR, error) {
	if pr, err := p.Forge.FindByBranch(ctx, p.Repo, branch); err != nil {
		return port.PR{}, err
	} else if pr != nil && pr.State == "open" {
		return *pr, nil
	}
	wd, err := p.Forge.Checkout(ctx, p.Repo)
	if err != nil {
		return port.PR{}, err
	}
	defer os.RemoveAll(wd)
	for rel, b := range files {
		path := filepath.Join(wd, filepath.FromSlash(rel))
		if !strings.HasPrefix(path, filepath.Clean(wd)+string(filepath.Separator)) {
			return port.PR{}, fmt.Errorf("learn: file %q outside the repo", rel)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return port.PR{}, err
		}
		if err := os.WriteFile(path, b, 0o644); err != nil {
			return port.PR{}, err
		}
	}
	return p.Forge.Open(ctx, p.Repo, branch, title, body, wd)
}

// Data: what learn reads from the ledger (merged outcomes and cases).
type Data struct {
	Outcomes []contract.Outcome
	Cases    map[string]*contract.Case
}

// LoadFromForge reads the default branch of the ledger repo: outcomes through internal/ledger, cases
// from a checkout (cases/<category>/<id>.json).
func LoadFromForge(ctx context.Context, f port.Forge, repo string) (*Data, error) {
	outs, err := ledger.New(f, repo).Outcomes(ctx, "", "", 0)
	if err != nil {
		return nil, err
	}
	wd, err := f.Checkout(ctx, repo)
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(wd)
	cases, err := ReadCases(wd)
	if err != nil {
		return nil, err
	}
	return &Data{Outcomes: outs, Cases: cases}, nil
}

// Config of a learn run.
type Config struct {
	Data     *Data
	Rules    *rule.Set // existing rules (coverage check)
	Dataset  string    // bundle directory (evidence of drafted rules is evaluated on bundles)
	Model    port.Model
	Proposer Proposer
	MinCases int // default 3
	// VerifiedOnly: count only cases whose fix verifiably removed the cause (see the package comment).
	VerifiedOnly bool
	// WithoutHumanLabel (needs VerifiedOnly; off by default): a case without a human label counts too — the platform's
	// verification that the fix removed the cause is then the only referee (a lab without labelers; the answer key
	// stays outside). A case labeled "incorrect" never counts.
	WithoutHumanLabel bool
	MaxAttempts       int // drafts per category, default 3
	// CategoryBudget: stop drafting a category once its calls cost this many USD (0 = no cap).
	CategoryBudget float64
	Log            io.Writer
	Now            func() time.Time
	// With VerifiedOnly, a valid draft becomes a knowledge entry candidate (status shadow, provenance model with the
	// source incidents, version 1) and goes through the thymus screen (knowledge.Screen) with Policy (zero =
	// knowledge.DefaultPolicy; MinCases 0 = its min_verified_cases): only a candidate that passes is proposed, with the
	// screening in its envelope. ScreenCorpus: look-alike, control and normal cases it is screened on besides the
	// ledger's past incidents (replayed from their bundles).
	Policy       knowledge.Policy
	ScreenCorpus []knowledge.ScreenCase
	// Evidence: what a drafted rule's evidence is and what it is validated on. "" (EvidenceBundle, the default): bundle
	// queries, evaluated on each case's bundle in Dataset. EvidenceSymptom: only the facts the platform itself writes on
	// the symptom (labels remedy_*: cluster state, recent changes, ...) through literal evidence and label conditions —
	// a rule that runs live as it is validated — evaluated on each case's recorded symptom (facts.go); no bundles.
	Evidence string
	// AdmitDataClasses (symptom evidence only; empty = the default): data classes admitted besides the bundle data rule
	// (synthetic INC-1* outside GKE), read from the case's ledger.AnnotationDataClass — e.g. synthetic for the zoo's
	// cases. Empty: only the bundle rule, as before.
	AdmitDataClasses []string
}

// Row: one line of the validation table.
type Row struct {
	Case     string
	Positive bool                // one of the rule's own cases
	Matched  bool                // the rule matched
	OK       bool                // positive && matched, or !positive && !matched
	Values   map[string]*float64 // evidence values
	Note     string
}

// Proposal: the result for one category.
type Proposal struct {
	Category string
	Cases    []string
	Rule     *contract.Rule
	YAML     string
	Table    []Row
	Valid    bool
	Problems []string // last attempt's problems
	Attempts int
	Branch   string
	PR       *port.PR
	PRBody   string
	CostUSD  float64
	Skipped  string // why the category was not drafted
	GaveUp   bool   // the model said no rule can meet the constraints
	// Screen: the thymus screen's result (VerifiedOnly); Rejected: it failed, nothing was proposed.
	Screen   *knowledge.ScreenResult
	Rejected bool
	// Unlabeled: source cases without a human label (Config.WithoutHumanLabel).
	Unlabeled []string
}

// Candidate: a category eligible for migration.
type Candidate struct {
	Category string
	Cases    []string // incident ids with correct AI outcomes
	// Unlabeled: the cases among Cases that count without a human label (Config.WithoutHumanLabel).
	Unlabeled []string
}

// Candidates: categories with ≥ min correct AI outcomes that no rule covers.
func Candidates(d *Data, set *rule.Set, minCases int) ([]Candidate, []string) {
	return CandidatesOf(d, set, minCases, false)
}

// causeRemoved: the outcome is a resolution whose cause check held (not the alert alone, not the pods' rollout).
func causeRemoved(o contract.Outcome) bool {
	if o.State != contract.OutcomeResolved || o.Cure == contract.CureRollout {
		return false
	}
	for _, v := range o.Verified {
		if v == contract.VerifiedCause {
			return true
		}
	}
	return false
}

// CandidatesOf: Candidates, with verifiedOnly counting only the cases whose fix verifiably removed the cause.
func CandidatesOf(d *Data, set *rule.Set, minCases int, verifiedOnly bool) ([]Candidate, []string) {
	return candidates(d, set, minCases, verifiedOnly, false, nil)
}

// candidates: CandidatesOf; withoutLabel (with verifiedOnly) also counts the verified cases nobody labeled.
//
// fires (nil = the old check): the coverage check by firing, used with VerifiedOnly. A category some existing rule
// names is covered only on the cases where an existing rule actually concludes that category (fires returns its id,
// "" = none does); those cases are dropped from the candidate, the rest may still be drafted from. A rule of the same
// category that fires on none of them does not cover them: the AI, not the rule, handled those incidents. Without
// fires, a category any rule names is skipped as before.
func candidates(d *Data, set *rule.Set, minCases int, verifiedOnly, withoutLabel bool, fires func(id, category string) string) ([]Candidate, []string) {
	covered := map[string]string{}
	if set != nil {
		for _, r := range set.Rules {
			covered[r.Category] = r.ID
		}
	}
	by := map[string][]string{}
	unverified := map[string]int{}
	unlabeled := map[string]bool{}
	for _, o := range d.Outcomes {
		label := o.Human == "correct" || (withoutLabel && verifiedOnly && o.Human == "")
		if o.By != "ai" || !label || o.Category == "" || o.Track == contract.TrackMitigation {
			continue // a mitigation's label judges the mitigation, not the category
		}
		if _, ok := d.Cases[o.Incident]; !ok {
			continue
		}
		if verifiedOnly && !causeRemoved(o) {
			unverified[o.Category]++
			continue
		}
		by[o.Category] = append(by[o.Category], o.Incident)
		if o.Human == "" {
			unlabeled[o.Incident] = true
		}
	}
	var out []Candidate
	var notes []string
	cats := make([]string, 0, len(by))
	for c := range by {
		cats = append(cats, c)
	}
	for c := range unverified {
		if _, ok := by[c]; !ok {
			cats = append(cats, c)
		}
	}
	sort.Strings(cats)
	for _, c := range cats {
		ids := by[c]
		sort.Strings(ids)
		if covered[c] != "" && fires != nil && len(ids) > 0 {
			var kept, hit []string
			rules := map[string]bool{}
			for _, id := range ids {
				if r := fires(id, c); r != "" {
					hit = append(hit, id)
					rules[r] = true
				} else {
					kept = append(kept, id)
				}
			}
			names := make([]string, 0, len(rules))
			for r := range rules {
				names = append(names, r)
			}
			sort.Strings(names)
			switch {
			case len(kept) == 0:
				notes = append(notes, fmt.Sprintf("%s: 已有规则 %s 在全部 %d 个案例上命中（同一结论），已覆盖，跳过", c, strings.Join(names, "、"), len(hit)))
				continue
			case len(hit) > 0:
				notes = append(notes, fmt.Sprintf("%s: 已有规则 %s 在 %d 个案例上命中（%s），这些不作来源案例；其余 %d 个照常计算", c, strings.Join(names, "、"), len(hit), strings.Join(hit, "、"), len(kept)))
			default:
				notes = append(notes, fmt.Sprintf("%s: 类别已有规则 %s，但在这 %d 个案例上都没有命中，不算覆盖", c, covered[c], len(kept)))
			}
			ids = kept
		}
		switch {
		case covered[c] != "" && fires == nil:
			notes = append(notes, fmt.Sprintf("%s: 已有规则 %s 覆盖，跳过", c, covered[c]))
		case len(ids) < minCases && unverified[c] > 0:
			notes = append(notes, fmt.Sprintf("%s: 只有 %d 个确认正确且原因确已去掉的 AI 案例（需要 %d；另有 %d 个只是告警消失或换 pod 后好的，不算），跳过", c, len(ids), minCases, unverified[c]))
		case len(ids) < minCases:
			notes = append(notes, fmt.Sprintf("%s: 只有 %d 个确认正确的 AI 案例（需要 %d），跳过", c, len(ids), minCases))
		default:
			cand := Candidate{Category: c, Cases: ids}
			for _, id := range ids {
				if unlabeled[id] {
					cand.Unlabeled = append(cand.Unlabeled, id)
				}
			}
			out = append(out, cand)
		}
	}
	return out, notes
}

// Run drafts, validates and proposes rules for every candidate.
func Run(ctx context.Context, cfg Config) ([]Proposal, []string, error) {
	if cfg.Policy == (knowledge.Policy{}) {
		cfg.Policy = knowledge.DefaultPolicy
	}
	if cfg.MinCases == 0 {
		cfg.MinCases = 3
		if cfg.VerifiedOnly {
			cfg.MinCases = cfg.Policy.MinVerifiedCases
		}
	}
	if cfg.MaxAttempts == 0 {
		cfg.MaxAttempts = 3
	}
	if err := checkAdmit(cfg); err != nil {
		return nil, nil, err
	}
	if cfg.WithoutHumanLabel && !cfg.VerifiedOnly {
		return nil, nil, errors.New("learn: without a human label needs VerifiedOnly (the platform's cause check is then the referee)")
	}
	if cfg.Log == nil {
		cfg.Log = io.Discard
	}
	var pl pool
	switch cfg.Evidence {
	case EvidenceBundle:
		// Data rule: only synthetic cases may reach the model or be evaluated.
		pl = pool{subj: map[string]subject{}}
		for id, c := range cfg.Data.Cases {
			if err := bundle.Allowed(id, c.Symptom.Labels["cluster"]); err != nil {
				delete(cfg.Data.Cases, id)
				continue
			}
			b, err := bundle.Load(filepath.Join(cfg.Dataset, id+".json"))
			if err != nil {
				return nil, nil, fmt.Errorf("learn: case %s: %w", id, err)
			}
			pl.subj[id] = bundleSubject(b)
			pl.ids = append(pl.ids, id)
		}
		sort.Strings(pl.ids)
	case EvidenceSymptom:
		pl = symptomPool(ctx, cfg)
	default:
		return nil, nil, fmt.Errorf("learn: evidence %q: want %q (bundle) or %q", cfg.Evidence, EvidenceBundle, EvidenceSymptom)
	}
	var fires func(id, category string) string
	if cfg.VerifiedOnly {
		fires = pl.firing(ctx, cfg.Rules)
	}
	cands, notes := candidates(cfg.Data, cfg.Rules, cfg.MinCases, cfg.VerifiedOnly, cfg.WithoutHumanLabel, fires)
	var out []Proposal
	var proposed []contract.Rule // drafts of this run that ship (their priorities are taken, freePriority)
	for _, c := range cands {
		fmt.Fprintf(cfg.Log, "== %s: %d 个案例 %v\n", c.Category, len(c.Cases), c.Cases)
		p, err := draft(ctx, cfg, c, pl, proposed)
		if err != nil {
			return out, notes, err
		}
		if p.YAML != "" {
			proposed = append(proposed, *p.Rule)
		}
		out = append(out, p)
	}
	return out, notes, nil
}

func spent(m port.Model) float64 {
	if s, ok := m.(ai.Spender); ok {
		return s.Spent()
	}
	return 0
}

func draft(ctx context.Context, cfg Config, c Candidate, pl pool, proposed []contract.Rule) (Proposal, error) {
	p := Proposal{Category: c.Category, Cases: c.Cases, Unlabeled: c.Unlabeled}
	before := spent(cfg.Model)
	defer func() { p.CostUSD = spent(cfg.Model) - before }()
	layer, _ := ai.LayerOf(c.Category)
	prompt := draftPrompt(cfg, c, layer, len(pl.ids))
	if cfg.Evidence == EvidenceSymptom {
		prompt = factsPrompt(cfg, c, layer, pl)
	}
	var feedback string
	for p.Attempts < cfg.MaxAttempts {
		if cfg.CategoryBudget > 0 && spent(cfg.Model)-before >= cfg.CategoryBudget {
			p.Problems = append(p.Problems, fmt.Sprintf("类别费用上限 $%.2f 已用完", cfg.CategoryBudget))
			break
		}
		p.Attempts++
		text, err := cfg.Model.Complete(ctx, prompt+feedback)
		if err != nil {
			p.Problems = []string{"模型调用失败：" + err.Error()}
			if errors.Is(err, ai.ErrBudget) || ctx.Err() != nil {
				return p, nil
			}
			continue // a failed call (e.g. timeout) uses up one attempt
		}
		if why := giveUp(text); why != "" {
			p.Problems = []string{"模型认为在这些约束下写不出可靠的规则：" + why}
			p.GaveUp = true
			break
		}
		r, problems := parseRule(text)
		var table []Row
		if len(problems) == 0 {
			table, problems = validate(ctx, r, c, pl)
		}
		p.Rule, p.Table, p.Problems = r, table, problems
		fmt.Fprintf(cfg.Log, "  第 %d 稿: %d 个问题\n", p.Attempts, len(problems))
		if len(problems) == 0 {
			p.Valid = true
			break
		}
		feedback = "\n\n## Your previous draft was rejected by the platform's validation\n" + text + "\nProblems:\n- " +
			strings.Join(problems, "\n- ") + "\n" + tableText(table) + "\nReturn a corrected rule (JSON only)."
	}
	if !p.Valid {
		return p, nil
	}
	if prio := freePriority(*p.Rule, cfg.Rules, proposed); prio != p.Rule.Priority {
		fmt.Fprintf(cfg.Log, "  优先级 %d 和已有规则或本次的其他稿重叠, 改为 %d\n", p.Rule.Priority, prio)
		p.Rule.Priority = prio
	}
	if cfg.VerifiedOnly {
		if !screen(ctx, cfg, &p, c, pl) {
			fmt.Fprintf(cfg.Log, "  筛选未通过: %s\n", strings.Join(p.Screen.Reasons, "; "))
			return p, nil
		}
	}
	y, err := RuleYAML(*p.Rule, c)
	if err != nil {
		return p, err
	}
	p.YAML = y
	files := map[string][]byte{"rules/" + p.Rule.ID + ".yaml": []byte(y)}
	for _, id := range c.Cases {
		rc := pl.subj[id].replayCase(*p.Rule, c, cfg.now())
		// the shipped case must replay offline through the engine
		set, _ := rule.NewSet([]*rule.Compiled{mustCompile(*p.Rule)})
		if res := diagnose.RunCase(ctx, set, rc); !res.OK() {
			return p, fmt.Errorf("learn: replay case %s fails: %v %s", rc.ID, res.Err, res.Failure)
		}
		b, _ := json.MarshalIndent(rc, "", "  ")
		files[ledger.CasePath(c.Category, rc.ID)] = append(b, '\n')
	}
	p.Branch = "remedy/learn-" + p.Rule.ID
	p.PRBody = PRBody(p, cfg.Model.ID())
	if p.Screen != nil {
		p.PRBody += ScreenBody(*p.Screen)
	}
	if cfg.Proposer != nil {
		pr, err := cfg.Proposer.Propose(ctx, p.Branch, fmt.Sprintf("新规则 %s（经验迁移：%s）", p.Rule.ID, c.Category), p.PRBody, files)
		if err != nil {
			return p, err
		}
		p.PR = &pr
	}
	return p, nil
}

func (c Config) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now().UTC()
}

func mustCompile(r contract.Rule) *rule.Compiled {
	c, err := rule.Compile(r)
	if err != nil {
		panic(err)
	}
	return c
}

func draftPrompt(cfg Config, c Candidate, layer contract.Layer, total int) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, `You turn repeated AI diagnoses into a deterministic diagnosis rule (rule/v1) for remedy-platform.

The AI diagnosed category %q correctly in the %d incidents below (%s). No existing rule covers it.
Draft ONE rule that matches all of these incidents and none of the other %d incidents in the case set (other categories).
The platform evaluates your rule's evidence queries itself on every incident and rejects the draft otherwise.

Reply with ONE JSON object only (no prose, no code fences):
{"schema":"rule/v1","id":"<lowercase-with-dashes>","category":%q,"when":{"target_kind":["k8s-workload"]},
 "evidence":[{"name":"<snake_case>","source":"bundle","query":"<bundle query>"}, ...],
 "match":"<boolean expression over evidence names, e.g. heap_growth > 2e8 && restarts >= 1>",
 "cause":"<one sentence, Chinese>","layer":%q,"excludes":["<wrong fixes, Chinese>"],
 "fix":<structured fix or null>,"priority":10}

Constraints:
- Evidence values are numbers only (text results count as missing, and missing evidence means no match). Use numeric queries:
  metric:<series>:max|min|last|first|avg|delta, k8s:restart_count | k8s:last_exit_code | k8s:limits.memory (bytes) | k8s:limits.cpu (cores) |
  k8s:pod_snapshot[0].<numeric field>, logs:grep:<regex> and events:grep:<regex> (value = number of matching lines).
- Do not use the character '$' anywhere (it is a template marker). Regexes are RE2; use (?i) for case-insensitive.
- A metric series may be absent in some incidents (query error = the rule cannot be evaluated there); prefer series present in all.
- Prefer few, robust evidences with generous thresholds that still separate this category; do not key on incident-specific values.
- The application can write anything into its own logs (it can only add lines, raising logs:grep counts). The platform
  raises every log count on every other case; if the rule then matches any of them, it is rejected. So the match must
  require a discriminating metric:, k8s: or events: condition (a vacuous one like "x >= 0" does not count).
- If no rule can meet these constraints with the available evidence (e.g. the only separating signal is log text), do not
  force one: reply {"give_up":"<why, one or two sentences>"} instead. A human then keeps this category on the AI path.
- layer must be %s. `, c.Category, len(c.Cases), confirmedBy(c, "a human confirmed each"), total-len(c.Cases), c.Category, layer, layer)
	if layer == contract.L0NoFix {
		sb.WriteString(`L0 means no fix: "fix": null.`)
	} else {
		sb.WriteString(`A fix is required, as one allowlisted op: gitops set-resources{fields: container, limits.cpu, limits.memory, requests.cpu, requests.memory} / set-probe{fields} / set-replicas{value} for L1; issue open-issue{fields: title, body} for L3/L4. Scalars only; mark values a human must choose in "needs_human".`)
	}
	sb.WriteString("\n\n## Incidents of this category (the AI's recorded queries and their results; observed data only)\n")
	for _, id := range c.Cases {
		cs := cfg.Data.Cases[id]
		fmt.Fprintf(&sb, "\n### %s\n", id)
		var keys []string
		for k := range cs.Recorded {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			r := cs.Recorded[k]
			line := r.Query + " → "
			if r.Value != nil {
				line += fmt.Sprintf("value=%g ", *r.Value)
			}
			if r.Text != "" {
				t, _ := ai.SanitizeText(r.Text)
				line += "text=" + strings.ReplaceAll(t, "\n", " ")
			}
			sb.WriteString("- " + line + "\n")
		}
	}
	return sb.String()
}

// giveUp: {"give_up": "reason"} — the model's way out when no rule can meet the constraints.
func giveUp(text string) string {
	i := strings.Index(text, "{")
	if i < 0 {
		return ""
	}
	var g struct {
		GiveUp string `json:"give_up"`
	}
	if err := json.NewDecoder(strings.NewReader(text[i:])).Decode(&g); err != nil {
		return ""
	}
	return truncate(g.GiveUp, 400)
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func parseRule(text string) (*contract.Rule, []string) {
	i := strings.Index(text, "{")
	if i < 0 {
		return nil, []string{"no JSON object in the reply"}
	}
	var r contract.Rule
	dec := json.NewDecoder(strings.NewReader(text[i:]))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return nil, []string{"not a rule/v1 JSON object: " + err.Error()}
	}
	return &r, nil
}

// validate checks a drafted rule mechanically. problems == nil means valid.
func validate(ctx context.Context, r *contract.Rule, c Candidate, pl pool) ([]Row, []string) {
	var problems []string
	if r.Category != c.Category {
		problems = append(problems, fmt.Sprintf("category %q, want %q", r.Category, c.Category))
	}
	if want, _ := ai.LayerOf(c.Category); r.Layer != want {
		problems = append(problems, fmt.Sprintf("layer %s, the category table says %s", r.Layer, want))
	}
	if pl.facts {
		problems = append(problems, factProblems(r)...)
	} else {
		trusted := false
		for _, e := range r.Evidence {
			if e.Source != bundle.SourceName {
				problems = append(problems, fmt.Sprintf("evidence %s: source %q, want bundle", e.Name, e.Source))
			}
			if !strings.HasPrefix(strings.TrimSpace(e.Query), "logs:") {
				trusted = true
			}
		}
		// Same principle as the AI diagnoser: log text is written by the observed application, so a rule
		// resting on logs alone could be triggered by anyone who can make the app log a line.
		if !trusted {
			problems = append(problems, "all evidence is log text (logs:grep); add at least one metric:, k8s: or events: evidence that the match uses")
		}
	}
	if r.Fix != nil {
		if _, err := ai.ValidateFix(*r.Fix, r.Layer); err != nil {
			problems = append(problems, "fix: "+err.Error())
		}
	}
	compiled, err := rule.Compile(*r)
	if err != nil {
		return nil, append(problems, "does not compile: "+err.Error())
	}
	set, err := rule.NewSet([]*rule.Compiled{compiled})
	if err != nil {
		return nil, append(problems, err.Error())
	}
	pos := map[string]bool{}
	for _, id := range c.Cases {
		pos[id] = true
	}
	var table []Row
	for _, id := range pl.ids {
		b := pl.subj[id]
		row := Row{Case: id, Positive: pos[id], Values: map[string]*float64{}}
		eng := &diagnose.Engine{Rules: set, Sources: b.sources}
		d, results, err := eng.Trace(ctx, b.symptom)
		for _, rr := range results {
			for _, ev := range rr.Evidence {
				row.Values[ev.Name] = ev.Value
			}
			if !rr.Matched && rr.Reason != "" {
				row.Note = rr.Reason
			}
		}
		if err != nil {
			row.Note = "无法求值：" + err.Error()
		} else {
			row.Matched = d.Rule == r.ID && d.Conclusion != nil && d.Conclusion.Category == c.Category
		}
		row.OK = row.Matched == row.Positive
		if why := pl.notJudged(id, c.Category); why != "" && !row.Positive {
			row.OK, row.Note = true, why // not judged: its true category is unknown or this one (symptom evidence)
		}
		if row.OK && !row.Positive && err == nil {
			if combo := logTrigger(compiled, r, row.Values, rule.NewVars(b.symptom).Labels()); combo != "" {
				row.OK = false
				row.Note = "日志可触发：" + combo
				problems = append(problems, fmt.Sprintf("log-triggerable false positive on %s: if the application wrote more log lines (%s) the rule would match; the non-log evidence does not discriminate", id, combo))
			}
		}
		if !row.OK {
			if row.Positive {
				problems = append(problems, fmt.Sprintf("does not match its own case %s (%s)", id, row.Note))
			} else {
				problems = append(problems, fmt.Sprintf("false positive: matches %s, which is not a %s case", id, c.Category))
			}
		}
		table = append(table, row)
	}
	return table, problems
}

// logTrigger: the observed application controls its logs and can only ADD lines, so every logs:
// evidence count can be pushed up. If raising some of them makes the rule match a case it must not
// match, the rule is triggerable by log text alone (e.g. a vacuous "restarts >= 0" next to a log
// count). Returns the triggering combination, or "".
func logTrigger(c *rule.Compiled, r *contract.Rule, vals map[string]*float64, labels map[string]string) string {
	var logEv []string
	for _, e := range r.Evidence {
		if strings.HasPrefix(strings.TrimSpace(e.Query), "logs:") {
			logEv = append(logEv, e.Name)
		}
	}
	if len(logEv) == 0 || len(logEv) > 6 {
		return ""
	}
	const pushed = 1e6
	for mask := 1; mask < 1<<len(logEv); mask++ {
		v := map[string]*float64{}
		for k, x := range vals {
			v[k] = x
		}
		var names []string
		for i, n := range logEv {
			if mask&(1<<i) != 0 {
				p := pushed
				v[n] = &p
				names = append(names, n)
			}
		}
		if c.Eval(v, labels).Matched {
			return strings.Join(names, "+") + " ↑"
		}
	}
	return ""
}

func tableText(rows []Row) string {
	var sb strings.Builder
	sb.WriteString("Validation table (case, own case?, matched, evidence values):\n")
	for _, r := range rows {
		fmt.Fprintf(&sb, "  %s own=%v matched=%v %s %s\n", r.Case, r.Positive, r.Matched, values(r.Values), r.Note)
	}
	return sb.String()
}

func values(v map[string]*float64) string {
	keys := make([]string, 0, len(v))
	for k := range v {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		if v[k] == nil {
			parts = append(parts, k+"=—")
		} else {
			parts = append(parts, fmt.Sprintf("%s=%.4g", k, *v[k]))
		}
	}
	return strings.Join(parts, " ")
}

// RuleYAML renders the rule with the JSON field names rule.Parse expects, plus a provenance header.
func RuleYAML(r contract.Rule, c Candidate) (string, error) {
	js, err := json.Marshal(r)
	if err != nil {
		return "", err
	}
	var m yaml.Node
	if err := yaml.Unmarshal(js, &m); err != nil { // JSON is YAML; keeps the field order
		return "", err
	}
	setBlockStyle(&m)
	b, err := yaml.Marshal(&m)
	if err != nil {
		return "", err
	}
	head := fmt.Sprintf("# 经验迁移（design §4.3）：由 AI 起草，来源案例 %s。\n# 平台已机械验证：能解析、命中全部来源案例、不命中案例集中的其他案例。需要人审后才能合并。\n",
		strings.Join(c.Cases, ", "))
	// round-trip check
	if _, err := rule.Parse(b, "draft"); err != nil {
		return "", fmt.Errorf("learn: rendered YAML does not parse: %w", err)
	}
	return head + string(b), nil
}

// setBlockStyle: JSON parses into flow-style nodes; render them as block YAML.
func setBlockStyle(n *yaml.Node) {
	n.Style = 0 // block collections, plain scalars (the encoder still quotes where YAML needs it)
	for _, c := range n.Content {
		setBlockStyle(c)
	}
}

// ReplayCase: a rule-replayable case/v1 (Recorded keyed by evidence name) for one source incident.
func ReplayCase(r contract.Rule, b *bundle.Bundle, c Candidate, at time.Time) *contract.Case {
	return bundleSubject(b).replayCase(r, c, at)
}

func (s subject) replayCase(r contract.Rule, c Candidate, at time.Time) *contract.Case {
	rec := map[string]contract.Recorded{}
	for _, e := range r.Evidence {
		v, text, err := s.eval(e)
		if err != nil {
			continue
		}
		rec[e.Name] = contract.Recorded{Source: e.Source, Query: e.Query, Value: v, Text: text}
	}
	return &contract.Case{
		Schema:   contract.SchemaCase,
		ID:       r.ID + "-" + strings.ToLower(s.id),
		Note:     replayNote(s.id, c, at),
		Symptom:  s.symptom,
		Recorded: rec,
		Expect:   contract.CaseExpect{Rule: r.ID, Category: r.Category, Layer: r.Layer},
	}
}

func replayNote(id string, c Candidate, at time.Time) string {
	for _, u := range c.Unlabeled {
		if u == id {
			return fmt.Sprintf("经验迁移：%s 的来源案例（AI 诊断为 %s，已修好且原因检查成立，没有人工标注），%s 录制", id, c.Category, at.Format("2006-01-02"))
		}
	}
	return fmt.Sprintf("经验迁移：%s 的来源案例（AI 诊断、人确认为 %s），%s 录制", id, c.Category, at.Format("2006-01-02"))
}

// confirmedBy: how the source cases were confirmed, for the prompt; labeled = the text when every one has a label.
func confirmedBy(c Candidate, labeled string) string {
	switch n := len(c.Unlabeled); {
	case n == 0:
		return labeled
	case n == len(c.Cases):
		return "nobody labeled them; the platform verified for each that the fix removed the cause"
	default:
		return fmt.Sprintf("%d confirmed by a human, %d unlabeled with the fix verified to have removed the cause", len(c.Cases)-n, n)
	}
}

// PRBody: the Chinese PR description with the validation table.
func PRBody(p Proposal, model string) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "## 经验迁移：类别 `%s` 的新规则 `%s`\n\n", p.Category, p.Rule.ID)
	fmt.Fprintf(&sb, "AI 已把 %d 个事件诊断为 `%s`，并且都被确认正确（%s）。这个类别还没有规则，所以由强模型（`%s`）起草了下面这条规则，以后同样的症状走规则，不再走 AI。\n\n",
		len(p.Cases), p.Category, strings.Join(p.Cases, "、"), model)
	if len(p.Unlabeled) > 0 {
		fmt.Fprintf(&sb, "其中 %d 个没有人工标注（%s）：只以平台验证的「修好且原因确已去掉」为准（--without-human-label）。\n\n", len(p.Unlabeled), strings.Join(p.Unlabeled, "、"))
	}
	fmt.Fprintf(&sb, "- 原因：%s\n- 修复层：%s\n", p.Rule.Cause, p.Rule.Layer)
	fmt.Fprintf(&sb, "- 条件：`%s`\n", p.Rule.Match)
	for _, e := range p.Rule.Evidence {
		fmt.Fprintf(&sb, "  - `%s` = `%s`\n", e.Name, e.Query)
	}
	if len(p.Rule.Excludes) > 0 {
		fmt.Fprintf(&sb, "- 明确排除的修法：%s\n", strings.Join(p.Rule.Excludes, "；"))
	}
	if p.Rule.Fix != nil {
		fmt.Fprintf(&sb, "- 修法：%s / %s\n", p.Rule.Fix.Plugin, p.Rule.Fix.Op)
	}
	fmt.Fprintf(&sb, "\n### 平台的机械验证（起草 %d 次）\n\n能解析 ✓ · 类别与修复层符合类别表 ✓ · 修法在白名单内 ✓ · 命中全部来源案例 ✓ · 不命中其他案例 ✓ · 随附案例可离线回放 ✓\n\n", p.Attempts)
	sb.WriteString("| 案例 | 来源案例 | 命中 | 结果 | 证据值 |\n|---|---|---|---|---|\n")
	for _, r := range p.Table {
		ok := "✓"
		if !r.OK {
			ok = "✗"
		}
		fmt.Fprintf(&sb, "| %s | %v | %v | %s | %s |\n", r.Case, yes(r.Positive), yes(r.Matched), ok, values(r.Values))
	}
	sb.WriteString("\n### 请人确认\n\n- 阈值是否过拟合这几个案例（案例很少，规则只说明在这些数据上能分开）。\n- 原因与修法的说法是否合适。\n- 本 PR 不会自动合并。\n")
	sb.WriteString("\n注：案例的「确认正确」在本演示中来自数据集 ground truth，代替人的确认。\n")
	return sb.String()
}

func yes(b bool) string {
	if b {
		return "是"
	}
	return "否"
}

// screen: the candidate as a knowledge entry (status shadow, provenance model + its source incidents, version 1)
// through the thymus screen. Past incidents are replayed from their bundles with the candidate's evidence (truth = their
// outcome, knowledge.TruthOf), the source incidents give the feature signatures; cfg.ScreenCorpus is added. Pass: the
// screening goes into the envelope on the rule and true. Fail: p.Rejected.
func screen(ctx context.Context, cfg Config, p *Proposal, c Candidate, pl pool) bool {
	env := knowledge.CandidateEnvelope(*p.Rule, knowledge.ByModel, cfg.Model.ID(), c.Cases)
	latest := map[string]contract.Outcome{}
	for _, o := range cfg.Data.Outcomes {
		if prev, ok := latest[o.Incident]; !ok || o.At.After(prev.At) {
			latest[o.Incident] = o
		}
	}
	own := map[string]bool{}
	for _, id := range c.Cases {
		own[id] = true
	}
	sigs := map[string]string{}
	var cases []knowledge.ScreenCase
	for _, id := range pl.ids {
		rc := pl.subj[id].replayCase(*p.Rule, c, cfg.now())
		if own[id] {
			sigs[id] = knowledge.CaseSignature(rc)
			continue
		}
		truth, ok := knowledge.TruthOf(latest[id])
		if !ok {
			continue
		}
		rc.ID = id
		cases = append(cases, knowledge.CaseScreen(rc, knowledge.CasePast, truth))
	}
	cases = append(cases, cfg.ScreenCorpus...)
	r := mustCompile(*p.Rule)
	res := knowledge.Screen(ctx, knowledge.ScreenInput{Rule: r, Envelope: env, Outcomes: cfg.Data.Outcomes, Signatures: sigs,
		Cases: cases, Policy: cfg.Policy})
	p.Screen = &res
	if !res.Pass {
		p.Rejected = true
		return false
	}
	knowledge.ApplyScreen(&env, res, cfg.now())
	p.Rule.Knowledge = &env
	return true
}

// ScreenBody: the PR description's screening section.
func ScreenBody(r knowledge.ScreenResult) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "\n### 胸腺筛选（%s）\n\n", r.Policy)
	fmt.Fprintf(&sb, "- 已验证的来源案例 %d 个（%s），不同特征签名 %d 个\n", len(r.VerifiedCases), strings.Join(r.VerifiedCases, "、"), r.Signatures)
	fmt.Fprintf(&sb, "- 在 %d 个过去正确诊断的事件和相近/对照案例上误报 %d 次（%d 个缺证据、无法回放）\n", r.Cases, len(r.WrongFires), len(r.Unevaluated))
	sb.WriteString("- 状态：影子（shadow）。合并后它只在旁边判断、不下结论；连续判对（以验证确认的原因为准）才会提议转为正式。\n")
	return sb.String()
}
