package server

// Two small additions made for the fault zoo (e2e/zoo), kept in this one file so they are easy to find,
// review and remove. Both read top-level keys of remedy.yaml that Config keeps in Extra, so Config itself
// is unchanged.
//
//	workload_repos:                 where fixes for a k8s workload go (contract.Target.Repo). Alert symptoms
//	  - {namespace: "storefront-.*", repo: /path/to/gitops}    carry no repo; without it a gitops fix of an
//	                                AI diagnosis fails in propose ("target has no repo"). Generic (not lab
//	                                only): first matching namespace regexp (anchored) wins.
//
//	lab: true                       LAB ONLY. Marks a throwaway environment (the zoo's own cluster, ledger and
//	gate: {lab_bypass: true}        gitops repo). lab_bypass lets AI conclusions of layer L0/L1/L2 through the
//	                                accuracy gate although the category has too few labeled samples, so the
//	                                zoo can exercise the PR path end to end. Refused unless mode is pr,
//	                                lab: true and data_class: synthetic are set; logged at WARN on every build and every bypassed
//	                                decision. L3/L4 stay report-only (the layer rule is not bypassed).

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/diagnose"
	"github.com/MIERAI/remedy-platform/internal/fixer/gitops"
	"github.com/MIERAI/remedy-platform/internal/i18n"
)

// WorkloadRepo: namespace regexp → forge repo id (absolute path = local git, owner/name = GitHub).
type WorkloadRepo struct {
	Namespace string `yaml:"namespace"`
	Repo      string `yaml:"repo"`
}

type extraConfig struct {
	Lab           bool           `yaml:"lab"`
	WorkloadRepos []WorkloadRepo `yaml:"workload_repos"`
}

func (c *Config) extra() (extraConfig, error) {
	var x extraConfig
	if len(c.Extra) == 0 {
		return x, nil
	}
	b, err := yaml.Marshal(c.Extra)
	if err != nil {
		return x, err
	}
	if err := yaml.Unmarshal(b, &x); err != nil {
		return x, fmt.Errorf("lab / gate / workload_repos: %w", err)
	}
	return x, nil
}

// checkExtra validates the keys of this file (called from check).
func (c *Config) checkExtra() error {
	x, err := c.extra()
	if err != nil {
		return err
	}
	if c.Gate.LabBypass {
		if !x.Lab {
			return fmt.Errorf("gate.lab_bypass is for lab environments only: set lab: true as well (never on a real system)")
		}
		if c.Mode != "" && c.Mode != ModePR {
			return fmt.Errorf("gate.lab_bypass: only with mode pr (mode %q)", c.Mode)
		}
		if c.dataClass() != DataSynthetic {
			return fmt.Errorf("gate.lab_bypass is for lab environments with synthetic data only: needs data_class: synthetic (it is %s; never on a real system)", c.dataClass())
		}
	}
	if c.Verify.Hold > 0 || c.Verify.Within > 0 {
		// shortened verify windows (every spec's hold / within) are for test beds: a real system confirms a fix
		// over the windows its rules and defaults state
		if !x.Lab {
			return fmt.Errorf("verify.hold / verify.within override every verify window: lab environments only (set lab: true)")
		}
		if c.dataClass() != DataSynthetic {
			return fmt.Errorf("verify.hold / verify.within override every verify window: lab environments with synthetic data only: needs data_class: synthetic (it is %s)", c.dataClass())
		}
	}
	if h := c.HorizontalScan; h != nil {
		if h.OpenPRs && (!x.Lab || (c.Mode != "" && c.Mode != ModePR)) {
			// a real system (and any report-only instance) only ever gets the report
			return fmt.Errorf("horizontal_scan.open_prs is for lab environments only: needs lab: true and mode pr")
		}
		if h.Scope != "" && h.Scope != "repo" && h.Scope != "namespace" {
			return fmt.Errorf("horizontal_scan.scope %q (repo | namespace)", h.Scope)
		}
		if h.Source != "" {
			if _, ok := c.Sources[h.Source]; !ok {
				return fmt.Errorf("horizontal_scan.source %q is not a source", h.Source)
			}
		}
		if h.MemoryFloor != "" {
			if _, ok := gitops.MemBytes(h.MemoryFloor); !ok {
				return fmt.Errorf("horizontal_scan.memory_floor %q is not a memory quantity", h.MemoryFloor)
			}
		}
		if h.Reports == "" && c.State == "" {
			return fmt.Errorf("horizontal_scan.reports (or state) is required")
		}
	}
	if g := c.Regression; g != nil {
		if g.Dir == "" {
			return fmt.Errorf("regression.dir is required")
		}
		if dc := c.regressionDataClass(); dc != "synthetic" && dc != "personal" {
			return fmt.Errorf("regression.data_class %q: synthetic | personal (never on an instance that sees company data)", dc)
		}
	}
	if err := c.checkPolicyTier(x.Lab); err != nil { // tier.go
		return err
	}
	for i, w := range x.WorkloadRepos {
		if w.Namespace == "" || w.Repo == "" {
			return fmt.Errorf("workload_repos[%d]: namespace and repo are required", i)
		}
		if _, err := regexp.Compile("^(?:" + w.Namespace + ")$"); err != nil {
			return fmt.Errorf("workload_repos[%d]: namespace: %w", i, err)
		}
	}
	return nil
}

// workloadRepos: the context provider of workload_repos (nil when none is configured).
func (c *Config) workloadRepos() *WorkloadRepos {
	x, _ := c.extra() // checked at load
	if len(x.WorkloadRepos) == 0 {
		return nil
	}
	p := &WorkloadRepos{}
	for _, w := range x.WorkloadRepos {
		repo := w.Repo
		if !strings.Contains(repo, "/") || strings.HasPrefix(repo, ".") { // same rule as ledger.repo
			repo = c.Path(repo)
		}
		p.rules = append(p.rules, workloadRepoRule{re: regexp.MustCompile("^(?:" + w.Namespace + ")$"), repo: repo})
	}
	return p
}

type workloadRepoRule struct {
	re   *regexp.Regexp
	repo string
}

// WorkloadRepos sets Target.Repo of k8s-workload symptoms that have none.
type WorkloadRepos struct{ rules []workloadRepoRule }

func (w *WorkloadRepos) Enrich(_ context.Context, s *contract.Symptom) error {
	if s.Target.Repo != "" || s.Target.Kind != "k8s-workload" || s.Target.Namespace == "" {
		return nil
	}
	for _, r := range w.rules {
		if r.re.MatchString(s.Target.Namespace) {
			s.Target.Repo = r.repo
			return nil
		}
	}
	return nil
}

// gate wraps the accuracy gate with the lab bypass when configured (and says so, loudly).
func (c *Config) gate(inner diagnose.Gate, log *slog.Logger) diagnose.Gate {
	if !c.Gate.LabBypass {
		return inner
	}
	log.Warn("LAB ONLY: gate.lab_bypass is on — AI conclusions (L0/L1/L2) open PRs without labeled samples. Never use this on a real system.")
	return &labBypassGate{inner: inner, log: log}
}

// LogGateBypassed: the message logged every time the lab bypass turns the gate's report-only answer into a PR (the zoo
// runner looks for it to mark a run: ZOO_MARK_GATE_BYPASS).
const LogGateBypassed = "LAB ONLY: accuracy gate bypassed"

// LogMitigationGateBypassed: the same for the mitigation track's gate.
const LogMitigationGateBypassed = "LAB ONLY: mitigation gate bypassed"

type labBypassGate struct {
	inner diagnose.Gate
	log   *slog.Logger
}

func (g *labBypassGate) Allow(ctx context.Context, category string, layer contract.Layer, by string) (bool, string, error) {
	ok, why, err := g.inner.Allow(ctx, category, layer, by)
	if err != nil || ok {
		return ok, why, err
	}
	if layer != contract.L0NoFix && layer != contract.L1Config && layer != contract.L2Spec {
		return false, why, nil
	}
	g.log.Warn(LogGateBypassed, "category", category, "layer", layer, "by", by, "gate_said", why)
	return true, i18n.T("lab.bypass", why), nil
}

// The gate keys AI samples by model and gates AI mitigations separately (gate.Accuracy, design §5 / §6.7): the
// bypass forwards those questions too, so the per-model and mitigation paths are bypassed the same way (and the
// inner gate's own answer is kept whenever it allows).

func (g *labBypassGate) AllowModel(ctx context.Context, category string, layer contract.Layer, by, model string) (bool, string, error) {
	if mg, ok := g.inner.(ai.ModelGate); ok {
		ok, why, err := mg.AllowModel(ctx, category, layer, by, model)
		if err != nil || ok {
			return ok, why, err
		}
		if layer != contract.L0NoFix && layer != contract.L1Config && layer != contract.L2Spec {
			return false, why, nil
		}
		g.log.Warn(LogGateBypassed, "category", category, "layer", layer, "by", by, "model", model, "gate_said", why)
		return true, i18n.T("lab.bypass", why), nil
	}
	return g.Allow(ctx, category, layer, by)
}

func (g *labBypassGate) AllowMitigation(ctx context.Context, op, by string) (bool, string, error) {
	return g.mitigation(ctx, op, by, "")
}

func (g *labBypassGate) AllowMitigationModel(ctx context.Context, op, by, model string) (bool, string, error) {
	return g.mitigation(ctx, op, by, model)
}

func (g *labBypassGate) mitigation(ctx context.Context, op, by, model string) (bool, string, error) {
	var ok bool
	var why string
	var err error
	switch inner := g.inner.(type) {
	case ai.ModelMitigationGate:
		ok, why, err = inner.AllowMitigationModel(ctx, op, by, model)
	case ai.MitigationGate:
		ok, why, err = inner.AllowMitigation(ctx, op, by)
	default:
		why = i18n.T("lab.no-mit-gate")
	}
	if err != nil || ok {
		return ok, why, err
	}
	g.log.Warn(LogMitigationGateBypassed, "op", op, "by", by, "model", model, "gate_said", why)
	return true, i18n.T("lab.bypass-mit", why), nil
}
