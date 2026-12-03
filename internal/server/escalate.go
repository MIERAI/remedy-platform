package server

import (
	"fmt"
	"time"

	"github.com/MIERAI/remedy-platform/internal/ai"
)

// EscalateConfig: `ai.escalate` (design §4.2). The primary model (ai.model) diagnoses first; when its
// outcome matches `when`, the escalation model diagnoses the same symptom and its diagnosis is used.
// Both are re-checked the same way; the accuracy gate keys samples by the model that diagnosed.
//
//	escalate:
//	  model: claude-sonnet-5-5   # pinned id; without command: the claude CLI
//	  cloud_ok: true             # required unless local: incident data goes to a cloud model
//	  max_per_day: 10            # escalations per UTC day (own quota, separate from ai.max_per_day)
//	  budget: 5                  # USD per process (claude CLI reports cost)
//	  when: [no_conclusion, recheck_failed, unknown, low_confidence]
//	  min_confidence: 0.5        # low_confidence threshold
type EscalateConfig struct {
	Model      string   `yaml:"model"`
	Command    []string `yaml:"command,omitempty"`     // like ai.command; empty = the claude CLI
	SystemFlag string   `yaml:"system_flag,omitempty"` // like ai.system_flag
	Timeout    Duration `yaml:"timeout"`
	Budget     float64  `yaml:"budget,omitempty"`
	MaxQueries int      `yaml:"max_queries"` // default 24 (ai.max_queries stays the primary's, default 16)
	MaxTurns   int      `yaml:"max_turns"`   // default: ai.max_turns
	MaxPerDay  int      `yaml:"max_per_day"` // required for a cloud model
	// BudgetPerDay: USD of this model per UTC day across processes (usage.go): a hard cap — an escalation starts
	// only with Reserve left, and the model's process budget is set to what is left. 0 = none.
	BudgetPerDay float64  `yaml:"budget_per_day,omitempty"`
	Reserve      float64  `yaml:"reserve,omitempty"` // default 0.5 USD
	When         []string `yaml:"when"`
	// MinConfidence: low_confidence below this (default 0.5).
	MinConfidence float64 `yaml:"min_confidence,omitempty"`
	// Local: the command runs a model on this host / a host of the same owner (e.g. Ollama). Without it
	// the escalation model is treated as a cloud model. The claude CLI is never local.
	Local bool `yaml:"local,omitempty"`
	// CloudOK: the operator accepts that incident data (alert labels, query results) is sent to a cloud
	// model. Only personal environments set it; company data never goes to cloud models (design §9).
	CloudOK bool `yaml:"cloud_ok,omitempty"`
}

// DefaultEscalateMaxQueries: the escalation model's query cap when none is configured.
const DefaultEscalateMaxQueries = 24

func (a *AIConfig) checkEscalate() error {
	e := a.Escalate
	if e == nil {
		return nil
	}
	if e.Model == "" {
		return fmt.Errorf("ai.escalate.model (pinned model id) is required")
	}
	if e.Model == a.Model && len(e.Command) == 0 && len(a.Command) == 0 {
		return fmt.Errorf("ai.escalate.model is the primary model itself")
	}
	if e.MaxQueries < 0 || e.MaxTurns < 0 || e.MaxPerDay < 0 || e.Budget < 0 {
		return fmt.Errorf("ai.escalate: negative limits")
	}
	if err := (ai.EscalationPolicy{When: e.When, MinConfidence: e.MinConfidence}).Validate(); err != nil {
		return fmt.Errorf("ai.escalate.%w", err)
	}
	if e.Local && len(e.Command) == 0 {
		return fmt.Errorf("ai.escalate.local: the claude CLI (no command) is a cloud model")
	}
	if !e.Local {
		if !e.CloudOK {
			return fmt.Errorf("ai.escalate: model %s is a cloud model: incident data would leave this environment; set cloud_ok: true only for personal environments (company data never goes to cloud models), or local: true for a local command", e.Model)
		}
		if e.MaxPerDay == 0 {
			return fmt.Errorf("ai.escalate.max_per_day: a cloud escalation model needs a daily quota")
		}
	}
	return nil
}

func (e *EscalateConfig) maxQueries() int {
	if e.MaxQueries > 0 {
		return e.MaxQueries
	}
	return DefaultEscalateMaxQueries
}

func (e *EscalateConfig) policy() ai.EscalationPolicy {
	return ai.EscalationPolicy{When: append([]string(nil), e.When...), MinConfidence: e.MinConfidence}
}

// modelConfig: the command of a model section (ai or ai.escalate): the claude CLI with the pinned model,
// or a plain-text command with "--model <id>" and the system prompt flag appended.
func modelConfig(model string, command []string, systemFlag string, timeout Duration, budget float64) ai.ModelConfig {
	cfg := ai.ClaudeConfig(model)
	cfg.Budget = budget
	if len(command) > 0 {
		if systemFlag == "" {
			systemFlag = "--system"
		}
		cfg = ai.ModelConfig{ID: model, Command: append(append([]string(nil), command...), "--model", model), SystemFlag: systemFlag}
	}
	if timeout > 0 {
		cfg.Timeout = time.Duration(timeout)
	}
	return cfg
}
