package ai

// Look-alike discrimination checklists ("before concluding X, rule out Y by checking Z").
//
// Some faults show the same symptom and differ in one field or in the wording of one event (an image pull that fails
// on name resolution vs on authorization vs on a missing tag; a pod that cannot be scheduled because its node is
// cordoned vs because no node has the selected label). A model that has seen the symptom tends to name the most
// familiar member of the group. The checklists are data (a YAML file, see eval/discriminate/), not prose in Go, and
// carry generic knowledge only: event reasons, error texts, fields to compare.
//
// Diagnoser.Discriminate nil = off: prompt, turns and parsing exactly as before. With it on, DiscriminateMode says
// how the lists reach the model:
//
//	prompt  every group is appended to the system prompt
//	gate    the first conclusion the platform would accept goes back once with a group's checklist (one extra turn,
//	        only when a turn is left) when all of these hold:
//	          - no "never" pattern matches the conclusion's answer fields (category, where and the extra fields);
//	          - the group's "family" matches those answer fields (the conclusion names a fault of the group);
//	          - the group's "signals" match the evidence (the investigation so far and the stated cause): the group's
//	            own events and errors were seen.
//	        The model concludes again. Same answer: the accepted conclusion stands as it was (no second re-check).
//	        Changed answer: re-checked as usual; if it does not hold, the accepted conclusion stands ("fallback"). A run
//	        that ends after the checklist without concluding again (turns used up, give up) keeps it too.
//	both    the two together
//
// The gate never refuses a conclusion and never relaxes the re-check: what stands was accepted by it.

import (
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// Discrimination modes.
const (
	DiscriminatePrompt = "prompt"
	DiscriminateGate   = "gate"
	DiscriminateBoth   = "both"
)

// Discrimination: the checklist file (version 1).
type Discrimination struct {
	// Knowledge: the knowledge/v1 envelopes of the groups (id lookalike:<group>, kind checklist), at most one per group;
	// a group without one is active, version 1, by a human. Not evaluated.
	Knowledge []contract.KnowledgeEnvelope `yaml:"knowledge,omitempty"`
	Version   int                          `yaml:"version"`
	// Never: RE2 patterns (case-insensitive) against the answer fields; a conclusion matching any is never sent back.
	Never  []string    `yaml:"never"`
	Groups []DiscGroup `yaml:"groups"`
	never  []*regexp.Regexp
}

// DiscGroup: one group of look-alike faults.
type DiscGroup struct {
	Name string `yaml:"name"`
	// Family: patterns against the answer fields (category, where, extra fields; not the free-text cause): the
	// conclusion names a fault of this group. Signals: patterns against the evidence (investigation log and cause):
	// the events / errors of this group were seen. The gate needs one of each.
	Family  []string `yaml:"family"`
	Signals []string `yaml:"signals"`
	// Read: how to read the deciding evidence (shown before the items; optional).
	Read   string     `yaml:"read"`
	Items  []DiscItem `yaml:"items"`
	family []*regexp.Regexp
	signal []*regexp.Regexp
}

// DiscItem: before concluding Before, rule out RuleOut by checking Check.
type DiscItem struct {
	Before  string `yaml:"before"`
	RuleOut string `yaml:"rule_out"`
	Check   string `yaml:"check"`
}

// DiscGateRecord: one checklist the gate sent back (recorded in Run). Outcome: kept (same answer, the accepted
// conclusion stands), changed (a new answer that held), fallback (a new answer that did not hold: the accepted one
// stands), kept-at-end (no new conclusion before the run ended).
type DiscGateRecord struct {
	Turn    int      `json:"turn"`
	Groups  []string `json:"groups"`
	Outcome string   `json:"outcome,omitempty"`
	// Original: the answer that was sent back (category / where / culprit object / extra fields).
	Original string `json:"original,omitempty"`
}

// discHeld: the accepted conclusion the gate sent back.
type discHeld struct {
	rep    reply
	hyps   []contract.Hypothesis
	conc   *contract.Conclusion
	extra  map[string]string // Run.Extra when it was held (Diagnoser.ExtraFields)
	text   string            // its reply
	answer string
}

// DiscEntryPrefix: the knowledge entry id of a checklist group is DiscEntryPrefix + the group's name.
const DiscEntryPrefix = "lookalike:"

// Envelope: the knowledge envelope of the named group; nil = none.
func (d *Discrimination) Envelope(group string) *contract.KnowledgeEnvelope {
	for i := range d.Knowledge {
		if d.Knowledge[i].ID == DiscEntryPrefix+group {
			return &d.Knowledge[i]
		}
	}
	return nil
}

// LoadDiscrimination reads and checks a checklist file.
func LoadDiscrimination(path string) (*Discrimination, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseDiscrimination(b)
}

func compileAll(what string, ps []string) ([]*regexp.Regexp, error) {
	var out []*regexp.Regexp
	for _, p := range ps {
		re, err := regexp.Compile("(?i)" + p)
		if err != nil {
			return nil, fmt.Errorf("discrimination: %s %q: %w", what, p, err)
		}
		out = append(out, re)
	}
	return out, nil
}

// ParseDiscrimination parses and checks a checklist document.
func ParseDiscrimination(b []byte) (*Discrimination, error) {
	var d Discrimination
	dec := yaml.NewDecoder(strings.NewReader(string(b)))
	dec.KnownFields(true)
	if err := dec.Decode(&d); err != nil {
		return nil, fmt.Errorf("discrimination: %w", err)
	}
	if d.Version != 1 {
		return nil, fmt.Errorf("discrimination: version %d (want 1)", d.Version)
	}
	if len(d.Groups) == 0 {
		return nil, fmt.Errorf("discrimination: no groups")
	}
	groups := map[string]bool{}
	for _, g := range d.Groups {
		groups[DiscEntryPrefix+g.Name] = true
	}
	enveloped := map[string]bool{}
	for i := range d.Knowledge {
		e := &d.Knowledge[i]
		if !groups[e.ID] || enveloped[e.ID] {
			return nil, fmt.Errorf("discrimination: knowledge[%d]: id %q is no group's or repeated", i, e.ID)
		}
		enveloped[e.ID] = true
		if err := e.Check(contract.KnowledgeChecklist, e.ID); err != nil {
			return nil, fmt.Errorf("discrimination: %w", err)
		}
	}
	var err error
	if d.never, err = compileAll("never", d.Never); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for gi := range d.Groups {
		g := &d.Groups[gi]
		if g.Name == "" || seen[g.Name] {
			return nil, fmt.Errorf("discrimination: group %d: empty or repeated name %q", gi, g.Name)
		}
		seen[g.Name] = true
		if len(g.Family) == 0 || len(g.Signals) == 0 || len(g.Items) == 0 {
			return nil, fmt.Errorf("discrimination: group %s: needs family, signals and items", g.Name)
		}
		if g.family, err = compileAll("group "+g.Name+" family", g.Family); err != nil {
			return nil, err
		}
		if g.signal, err = compileAll("group "+g.Name+" signals", g.Signals); err != nil {
			return nil, err
		}
		for ii, it := range g.Items {
			if strings.TrimSpace(it.Before) == "" || strings.TrimSpace(it.RuleOut) == "" || strings.TrimSpace(it.Check) == "" {
				return nil, fmt.Errorf("discrimination: group %s item %d: before, rule_out and check are required", g.Name, ii)
			}
		}
	}
	return &d, nil
}

func (d *Discrimination) inPrompt(mode string) bool {
	return d != nil && (mode == "" || mode == DiscriminatePrompt || mode == DiscriminateBoth)
}

func (d *Discrimination) inGate(mode string) bool {
	return d != nil && (mode == DiscriminateGate || mode == DiscriminateBoth)
}

func renderGroup(sb *strings.Builder, g DiscGroup) {
	fmt.Fprintf(sb, "[%s]\n", g.Name)
	if r := strings.TrimSpace(g.Read); r != "" {
		fmt.Fprintf(sb, "  %s\n", discLine(r))
	}
	for _, it := range g.Items {
		fmt.Fprintf(sb, "  - Before concluding %s, rule out %s: %s\n", discLine(it.Before), discLine(it.RuleOut), discLine(it.Check))
	}
}

func discLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// discPrompt: the system prompt section ("" when off or not in prompt mode).
func discPrompt(d *Discrimination, mode string) string {
	if !d.inPrompt(mode) {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("\nLOOK-ALIKE FAULTS — these faults share symptoms; the deciding evidence is named. Check it before you conclude:\n")
	for _, g := range d.Groups {
		renderGroup(&sb, g)
	}
	return sb.String()
}

func anyMatch(res []*regexp.Regexp, text string) bool {
	for _, re := range res {
		if re.MatchString(text) {
			return true
		}
	}
	return false
}

// answerFields: the conclusion's answer as text — category, where and the extra fields (not the free-text cause).
func answerFields(category, where string, extra map[string]string) string {
	parts := []string{category, where}
	for _, k := range slices.Sorted(maps.Keys(extra)) {
		parts = append(parts, extra[k])
	}
	return strings.Join(parts, "\n")
}

// discSelect: the groups the gate sends back for an accepted conclusion (in file order; none when a never pattern
// matches the answer fields).
func discSelect(d *Discrimination, c *contract.Conclusion, extra map[string]string, evidence string) []DiscGroup {
	if d == nil || c == nil {
		return nil
	}
	ans := answerFields(c.Category, c.Where, extra)
	if anyMatch(d.never, ans) {
		return nil
	}
	ev := evidence + "\n" + c.Cause
	var out []DiscGroup
	for _, g := range d.Groups {
		if anyMatch(g.family, ans) && anyMatch(g.signal, ev) {
			out = append(out, g)
		}
	}
	return out
}

// discAnswer: what "the same answer" means after the checklist: category, where, culprit object and the extra fields.
func discAnswer(c *concReq, extra map[string]string, fields []ExtraField) string {
	if c == nil {
		return ""
	}
	parts := []string{norm1(c.Category), norm1(c.Where), norm1(c.CulpritObject)}
	for _, f := range fields {
		parts = append(parts, norm1(extra[f.Name]))
	}
	return strings.Join(parts, "|")
}

func norm1(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

// evidenceText: the investigation so far as the model saw it.
func (st *runState) evidenceText() string { return strings.Join(st.log, "\n") }

// discRestore: the held conclusion stands; its extra fields and reply become the run's again.
func (st *runState) discRestore(h *discHeld, outcome string) {
	st.run.Extra = maps.Clone(h.extra)
	if len(st.d.ExtraFields) > 0 {
		st.run.ExtraReply = h.text
	}
	st.discOutcome(outcome)
}

func (st *runState) discOutcome(outcome string) {
	if n := len(st.run.DiscGates); n > 0 {
		st.run.DiscGates[n-1].Outcome = outcome
	}
}

// discFeedback: what the gate sends back.
func discFeedback(gs []DiscGroup) string {
	var sb strings.Builder
	sb.WriteString("[platform] before this conclusion is final: it belongs to a group of look-alike faults. Go through the checklist below " +
		"against the evidence. If a deciding fact is not in your investigation yet, query it now. Then conclude again: keep the " +
		"conclusion if the checks support it, change it if they point to a look-alike. Write the whole conclusion again, every " +
		"field including any extra conclusion fields, so that they agree with it. This is a checklist, not a verdict.\n")
	for _, g := range gs {
		renderGroup(&sb, g)
	}
	return strings.TrimRight(sb.String(), "\n")
}
