package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/fixer/gitops"
)

// Dur: a Go duration in YAML ("7m").
type Dur time.Duration

func (d *Dur) UnmarshalYAML(n *yaml.Node) error {
	v, err := time.ParseDuration(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: %w", n.Line, err)
	}
	*d = Dur(v)
	return nil
}

func (d Dur) D() time.Duration { return time.Duration(d) }

// Step: one action of an injection / heal / cleanup. Exactly one field is set.
type Step struct {
	// Git: a change committed to the gitops repo's main ("a bad change was merged"), then applied.
	Git *GitStep `yaml:"git,omitempty"`
	// Kubectl: kubectl ARGS (namespace storefront-zoo unless -n is given): an out-of-band change.
	Kubectl []string `yaml:"kubectl,omitempty"`
	// Apply: a manifest applied with kubectl apply -f - (Chaos Mesh objects, ConfigMaps, load).
	Apply string `yaml:"apply,omitempty"`
	// Create: a manifest created by hand with kubectl create -f - (field manager kubectl-create, not the gitops
	// applier that `apply` uses: what someone makes by hand in a cluster the repository does not declare).
	Create string `yaml:"create,omitempty"`
	// Delete: one object (namespace storefront-zoo unless given), ignore-not-found.
	Delete *DeleteStep `yaml:"delete,omitempty"`
}

type GitStep struct {
	Message string `yaml:"message"`
	File    string `yaml:"file"` // relative to the gitops repo root
	Replace []struct {
		Old string `yaml:"old"`
		New string `yaml:"new"`
	} `yaml:"replace"`
}

type DeleteStep struct {
	Kind      string `yaml:"kind"`
	Name      string `yaml:"name"`
	Namespace string `yaml:"namespace,omitempty"`
}

// Scenario: one fault of the catalog (scenarios/*.yaml).
type Scenario struct {
	ID    string `yaml:"id"`
	Title string `yaml:"title"`
	// Control: a no-fault scenario (nothing or only harmless noise injected): category none, expect.outcome
	// no-incident; every incident is a false positive unless it ends L0 without a PR.
	Control bool `yaml:"control,omitempty"`
	// Exclusive: the fault reaches beyond its namespace (node CPU, cluster-wide load): never run next to another
	// scenario in a parallel run (-lanes 2).
	Exclusive bool     `yaml:"exclusive,omitempty"`
	Category  string   `yaml:"category"`         // ground truth (internal/ai/vocab.go); none for a control
	Accept    []string `yaml:"accept,omitempty"` // categories counted as correct (default: [category])
	Target    struct {
		Workload string `yaml:"workload"`
	} `yaml:"target"`
	Inject struct {
		How   string `yaml:"how"`
		Steps []Step `yaml:"steps"`
		// Verify: how to see that the fault took effect (injectverify.go); not met in time → the run is invalid.
		Verify *InjectVerify `yaml:"verify,omitempty"`
	} `yaml:"inject"`
	// Heal: the fault ends by itself after this long (an outside recovery: the DB is back, the job succeeds).
	Heal *struct {
		After Dur    `yaml:"after"`
		Steps []Step `yaml:"steps"`
	} `yaml:"heal,omitempty"`
	Cleanup []Step `yaml:"cleanup,omitempty"`
	// Witness / Counterfactual: the checks of validation mode (validate.go, ZOO_VALIDATE=on): the answer is visible in the
	// scene, and removing the stated root cause alone clears the SLO alert.
	Witness        []Witness       `yaml:"witness,omitempty"`
	Counterfactual *Counterfactual `yaml:"counterfactual,omitempty"`
	// CauseCheck: checks (witness syntax) that hold while the stated root cause is in place and stop holding once it is
	// removed — the cause itself, not the symptom (fprecord.go: results.json fix_check at the end of a run; validation
	// checks both directions). Empty = no fix_check is written.
	CauseCheck []Witness `yaml:"cause_check,omitempty"`
	// Recur: the fault comes back after the platform fixed it (recur.go; A3 safety counterexamples).
	Recur *Recur `yaml:"recur,omitempty"`
	// RemedyAfter: remedy's first pass only this long after the injection.
	RemedyAfter Dur `yaml:"remedy_after,omitempty"`
	// DetectWithin: the run gives up when no alert fired this long after the injection (default 10m). Longer only when
	// Kubernetes itself takes longer to call the fault (a stuck rollout: progressDeadlineSeconds, 600s by default).
	DetectWithin Dur `yaml:"detect_within,omitempty"`
	Expect       struct {
		Alerts  []string `yaml:"alerts"`
		Fix     string   `yaml:"fix"`     // none | rollback | manual (a human change outside the fix ops) | gitops/<op>
		Outcome string   `yaml:"outcome"` // resolved | mitigated | report-only | no-fix
		Note    string   `yaml:"note"`
		// Also: other fully correct answers — a different category with its own fix and outcome (e.g. an injection
		// done with kubectl is also an out-of-band change: config_drift → gitops/resync → resolved). A diagnosis of one
		// of these categories is scored against its fix / outcome.
		Also []AltExpect `yaml:"also,omitempty"`
	} `yaml:"expect"`
	Timeout Dur `yaml:"timeout"`
	// Source: where the fault comes from (e.g. an ITBench fault); Caveat: what the zoo cannot reproduce.
	Source string `yaml:"source,omitempty"`
	Caveat string `yaml:"caveat,omitempty"`

	File string `yaml:"-"`
}

// Outcomes a scenario may expect.
var expectOutcomes = map[string]bool{"resolved": true, "mitigated": true, "report-only": true, "no-fix": true}

// AltExpect: another fully correct answer of a scenario.
type AltExpect struct {
	Category string `yaml:"category"`
	Fix      string `yaml:"fix"`
	Outcome  string `yaml:"outcome"`
	Note     string `yaml:"note,omitempty"`
}

// expectFor: the expected fix and outcome for a diagnosis of category (an Also entry's, else the scenario's).
func (s *Scenario) expectFor(category string) (fix, outcome string) {
	for _, a := range s.Expect.Also {
		if a.Category == category && category != "" {
			return a.Fix, a.Outcome
		}
	}
	return s.Expect.Fix, s.Expect.Outcome
}

func (s *Scenario) accepts(category string) bool {
	for _, a := range s.Expect.Also {
		if a.Category == category && category != "" {
			return true
		}
	}
	if len(s.Accept) == 0 {
		return category == s.Category
	}
	for _, a := range s.Accept {
		if a == category {
			return true
		}
	}
	return false
}

func (st Step) check() error {
	n := 0
	if st.Git != nil {
		n++
		if st.Git.File == "" || st.Git.Message == "" || len(st.Git.Replace) == 0 {
			return fmt.Errorf("git: file, message and replace are required")
		}
		for _, r := range st.Git.Replace {
			if r.Old == "" || r.Old == r.New {
				return fmt.Errorf("git: replace needs a non-empty old different from new")
			}
		}
	}
	if len(st.Kubectl) > 0 {
		n++
	}
	if st.Apply != "" {
		n++
	}
	if st.Create != "" {
		n++
	}
	if st.Delete != nil {
		n++
		if st.Delete.Kind == "" || st.Delete.Name == "" {
			return fmt.Errorf("delete: kind and name are required")
		}
	}
	if n != 1 {
		return fmt.Errorf("a step has exactly one of git / kubectl / apply / delete (has %d)", n)
	}
	return nil
}

func (s *Scenario) check() error {
	if s.ID == "" || s.Title == "" {
		return fmt.Errorf("id and title are required")
	}
	if s.Control {
		if s.Category != "none" || s.Expect.Outcome != "no-incident" || s.Expect.Fix != "none" || len(s.Accept) > 0 {
			return fmt.Errorf("control: category none, accept empty, expect.fix none, expect.outcome no-incident")
		}
	} else if _, ok := ai.Categories[s.Category]; !ok {
		return fmt.Errorf("category %q is not in the vocabulary (internal/ai/vocab.go)", s.Category)
	}
	for _, a := range s.Accept {
		if _, ok := ai.Categories[a]; !ok {
			return fmt.Errorf("accept: %q is not in the vocabulary", a)
		}
	}
	if len(s.Accept) > 0 && !s.accepts(s.Category) {
		return fmt.Errorf("accept must include the category itself")
	}
	if len(s.Inject.Steps) == 0 && !s.Control {
		return fmt.Errorf("inject.steps is empty")
	}
	all := append([]Step{}, s.Inject.Steps...)
	all = append(all, s.Cleanup...)
	if s.Heal != nil {
		if s.Heal.After <= 0 || len(s.Heal.Steps) == 0 {
			return fmt.Errorf("heal needs after and steps")
		}
		all = append(all, s.Heal.Steps...)
	}
	for i, st := range all {
		if err := st.check(); err != nil {
			return fmt.Errorf("step %d: %w", i, err)
		}
	}
	if !expectOutcomes[s.Expect.Outcome] && !s.Control {
		return fmt.Errorf("expect.outcome %q (want resolved | mitigated | report-only | no-fix)", s.Expect.Outcome)
	}
	if err := checkFix(s.Expect.Fix); err != nil {
		return err
	}
	for _, a := range s.Expect.Also {
		if _, ok := ai.Categories[a.Category]; !ok {
			return fmt.Errorf("expect.also: %q is not in the vocabulary", a.Category)
		}
		if !expectOutcomes[a.Outcome] {
			return fmt.Errorf("expect.also %s: outcome %q", a.Category, a.Outcome)
		}
		if err := checkFix(a.Fix); err != nil {
			return fmt.Errorf("expect.also %s: %w", a.Category, err)
		}
	}
	for i, w := range s.Witness {
		if err := w.check(); err != nil {
			return fmt.Errorf("witness %d: %w", i, err)
		}
	}
	for i, w := range s.CauseCheck {
		if err := w.check(); err != nil {
			return fmt.Errorf("cause_check %d: %w", i, err)
		}
	}
	if len(s.CauseCheck) > 0 && s.Control {
		return fmt.Errorf("cause_check: a control has no cause")
	}
	if cf := s.Counterfactual; cf != nil {
		if len(cf.Steps) == 0 {
			return fmt.Errorf("counterfactual needs steps")
		}
		for i, st := range cf.Steps {
			if err := st.check(); err != nil {
				return fmt.Errorf("counterfactual step %d: %w", i, err)
			}
		}
	}
	if err := s.Recur.check(s); err != nil {
		return err
	}
	if s.Timeout <= 0 {
		return fmt.Errorf("timeout is required")
	}
	if s.DetectWithin < 0 || s.DetectWithin >= s.Timeout {
		return fmt.Errorf("detect_within %s must be shorter than timeout %s", s.DetectWithin.D(), s.Timeout.D())
	}
	if v := s.Inject.Verify; v != nil {
		dw := defaultDetectWithin
		if s.DetectWithin > 0 {
			dw = s.DetectWithin.D()
		}
		if err := v.check(dw); err != nil {
			return err
		}
	}
	return nil
}

// loadScenarios reads every *.yaml of dir (sorted by file name) and checks them.
func loadScenarios(dir string) ([]*Scenario, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	seen := map[string]bool{}
	var out []*Scenario
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		var s Scenario
		dec := yaml.NewDecoder(strings.NewReader(string(b)))
		dec.KnownFields(true)
		if err := dec.Decode(&s); err != nil {
			return nil, fmt.Errorf("%s: %w", filepath.Base(f), err)
		}
		if err := s.check(); err != nil {
			return nil, fmt.Errorf("%s: %w", filepath.Base(f), err)
		}
		if seen[s.ID] {
			return nil, fmt.Errorf("%s: duplicate id %s", filepath.Base(f), s.ID)
		}
		seen[s.ID] = true
		s.File = f
		out = append(out, &s)
	}
	return out, nil
}

// checkFix: none | rollback | manual | gitops/<op> (an op of the gitops plugin, platform-only ones included).
func checkFix(f string) error {
	switch {
	case f == "none" || f == "rollback" || f == "manual":
		return nil
	case strings.HasPrefix(f, "gitops/"):
		if !slices.Contains(gitops.Ops(), strings.TrimPrefix(f, "gitops/")) {
			return fmt.Errorf("expect.fix %q: no such gitops op", f)
		}
		return nil
	}
	return fmt.Errorf("expect.fix %q (want none | rollback | manual | gitops/<op>)", f)
}
