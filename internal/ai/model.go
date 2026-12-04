package ai

import (
	"regexp"
	"strconv"

	"github.com/MIERAI/remedy-platform/internal/contract"

	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// ModelConfig: a model behind a command, like api-factory's factory.yaml (command + pinned id).
type ModelConfig struct {
	ID      string   `yaml:"id" json:"id"`           // pinned model id, e.g. claude-opus-5-5
	Command []string `yaml:"command" json:"command"` // argv; the prompt goes to stdin
	// SystemFlag: flag that takes a system prompt (claude: --system-prompt). Empty = the system
	// prompt is prepended to the user prompt.
	SystemFlag string        `yaml:"system_flag" json:"system_flag"`
	JSON       bool          `yaml:"json" json:"json"` // stdout is claude's --output-format json
	Timeout    time.Duration `yaml:"timeout" json:"timeout"`
	// Budget: stop (ErrBudget) before a call that could take total spend past this many USD.
	// 0 = no limit. Only enforceable when JSON reports cost.
	Budget float64 `yaml:"budget" json:"budget"`
}

// ClaudeConfig: the claude CLI with a pinned model, no tools, no MCP, no settings, no session —
// run from an empty directory so no CLAUDE.md or memory is loaded.
func ClaudeConfig(modelID string) ModelConfig {
	return ModelConfig{
		ID: modelID,
		Command: []string{"claude", "-p", "--model", modelID, "--output-format", "json", "--tools", "",
			"--strict-mcp-config", "--no-session-persistence", "--setting-sources", ""},
		SystemFlag: "--system-prompt",
		JSON:       true,
		Timeout:    5 * time.Minute,
	}
}

// ErrBudget: the next call could exceed the budget.
var ErrBudget = errors.New("model: budget exhausted")

// CommandModel implements port.Model by running a command.
type CommandModel struct {
	cfg ModelConfig
	dir string

	mu      sync.Mutex
	spent   float64
	calls   int
	maxCall float64
	log     []contract.AICall // every call (CallsSince)
}

// NCalls / CallsSince: the call log (cost accounting per incident: take NCalls before, CallsSince after).
func (m *CommandModel) NCalls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.log)
}

func (m *CommandModel) CallsSince(n int) []contract.AICall {
	m.mu.Lock()
	defer m.mu.Unlock()
	if n < 0 || n >= len(m.log) {
		return nil
	}
	return append([]contract.AICall(nil), m.log[n:]...)
}

// SetBudget: the process budget (USD, cumulative spend of this model) from now on; 0 = none. The escalation
// model's daily cap sets it to what is left of the day.
func (m *CommandModel) SetBudget(usd float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cfg.Budget = usd
}

// tokensRe: "tokens prompt=N out=M" on stderr (eval/ollama-model.py).
var tokensRe = regexp.MustCompile(`tokens prompt=(\d+) out=(\d+)`)

// NewCommandModel creates the model; it runs commands in a fresh empty temp directory.
func NewCommandModel(cfg ModelConfig) (*CommandModel, error) {
	if cfg.ID == "" || len(cfg.Command) == 0 {
		return nil, fmt.Errorf("model: id and command are required")
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 5 * time.Minute
	}
	dir, err := os.MkdirTemp("", "remedy-model-")
	if err != nil {
		return nil, err
	}
	return &CommandModel{cfg: cfg, dir: dir}, nil
}

func (m *CommandModel) ID() string { return m.cfg.ID }

// Spent: total USD reported by the command so far.
func (m *CommandModel) Spent() float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.spent
}

// Calls: number of completed calls.
func (m *CommandModel) Calls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls
}

// Close removes the temp directory.
func (m *CommandModel) Close() error { return os.RemoveAll(m.dir) }

func (m *CommandModel) Complete(ctx context.Context, prompt string) (string, error) {
	return m.CompleteSystem(ctx, "", prompt)
}

// claudeResult: the fields of `claude -p --output-format json` we use.
type claudeResult struct {
	Result       string                     `json:"result"`
	IsError      bool                       `json:"is_error"`
	Subtype      string                     `json:"subtype"`
	TotalCostUSD float64                    `json:"total_cost_usd"`
	ModelUsage   map[string]json.RawMessage `json:"modelUsage"`
	Usage        *struct {
		InputTokens   int `json:"input_tokens"`
		OutputTokens  int `json:"output_tokens"`
		CacheRead     int `json:"cache_read_input_tokens"`
		CacheCreation int `json:"cache_creation_input_tokens"`
	} `json:"usage"`
}

// CompleteSystem runs the command with a separate system prompt (cached by the provider across
// turns, so the static instructions are cheap after the first call).
func (m *CommandModel) CompleteSystem(ctx context.Context, system, prompt string) (string, error) {
	out, _, err := m.CompleteSystemCost(ctx, system, prompt)
	return out, err
}

// CompleteSystemCost is CompleteSystem that also returns this call's cost (USD).
func (m *CommandModel) CompleteSystemCost(ctx context.Context, system, prompt string) (string, float64, error) {
	m.mu.Lock()
	if m.cfg.Budget > 0 {
		next := max(m.maxCall*1.5, 0.05)
		if m.spent+next > m.cfg.Budget {
			m.mu.Unlock()
			return "", 0, fmt.Errorf("%w: spent $%.4f, next call up to ~$%.4f, budget $%.2f", ErrBudget, m.spent, next, m.cfg.Budget)
		}
	}
	m.mu.Unlock()

	args := append([]string(nil), m.cfg.Command[1:]...)
	if system != "" {
		if m.cfg.SystemFlag != "" {
			args = append(args, m.cfg.SystemFlag, system)
		} else {
			prompt = system + "\n\n" + prompt
		}
	}
	cctx, cancel := context.WithTimeout(ctx, m.cfg.Timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, m.cfg.Command[0], args...)
	cmd.Dir = m.dir
	cmd.Stdin = strings.NewReader(prompt)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	t0 := time.Now()
	runErr := cmd.Run()
	call := contract.AICall{At: t0.UTC(), Model: m.cfg.ID, Seconds: time.Since(t0).Round(time.Millisecond).Seconds()}
	if mm := tokensRe.FindStringSubmatch(errb.String()); mm != nil {
		call.TokensIn, _ = strconv.Atoi(mm[1])
		call.TokensOut, _ = strconv.Atoi(mm[2])
	}
	if cctx.Err() != nil {
		return "", 0, fmt.Errorf("model %s: timeout after %s", m.cfg.ID, m.cfg.Timeout)
	}
	if !m.cfg.JSON {
		if runErr != nil {
			return "", 0, fmt.Errorf("model %s: %v: %s", m.cfg.ID, runErr, tail(errb.String()))
		}
		m.account(ctx, 0, call)
		return out.String(), 0, nil
	}
	var r claudeResult
	if err := json.Unmarshal(out.Bytes(), &r); err != nil {
		if runErr != nil {
			return "", 0, fmt.Errorf("model %s: %v: %s", m.cfg.ID, runErr, tail(errb.String()+out.String()))
		}
		return "", 0, fmt.Errorf("model %s: output is not JSON: %v", m.cfg.ID, err)
	}
	call.USD = r.TotalCostUSD
	if r.Usage != nil {
		call.TokensIn = r.Usage.InputTokens + r.Usage.CacheRead + r.Usage.CacheCreation
		call.TokensOut = r.Usage.OutputTokens
	}
	m.account(ctx, r.TotalCostUSD, call) // cost counts even for failed calls
	cost := r.TotalCostUSD
	if r.IsError || runErr != nil {
		return "", cost, fmt.Errorf("model %s: error (%s): %s", m.cfg.ID, r.Subtype, tail(r.Result+errb.String()))
	}
	if len(r.ModelUsage) > 0 {
		if _, ok := r.ModelUsage[m.cfg.ID]; !ok {
			got := make([]string, 0, len(r.ModelUsage))
			for k := range r.ModelUsage {
				got = append(got, k)
			}
			return "", cost, fmt.Errorf("model %s: pinned model not used (got %v)", m.cfg.ID, got)
		}
	}
	return r.Result, cost, nil
}

func (m *CommandModel) account(ctx context.Context, cost float64, call contract.AICall) {
	RecordCall(ctx, call)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.log = append(m.log, call)
	m.spent += cost
	m.calls++
	m.maxCall = max(m.maxCall, cost)
}

func tail(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 400 {
		return "…" + s[len(s)-400:]
	}
	return s
}

// Coster: a model that reports each call's cost.
type Coster interface {
	CompleteSystemCost(ctx context.Context, system, prompt string) (string, float64, error)
}

// Meter wraps a Coster and counts only the calls made through it (per-incident cost when several
// diagnoses share one model concurrently).
type Meter struct {
	M interface {
		ID() string
		Coster
	}
	mu    sync.Mutex
	spent float64
}

func (m *Meter) ID() string { return m.M.ID() }

func (m *Meter) Complete(ctx context.Context, prompt string) (string, error) {
	return m.CompleteSystem(ctx, "", prompt)
}

func (m *Meter) CompleteSystem(ctx context.Context, system, prompt string) (string, error) {
	out, cost, err := m.M.CompleteSystemCost(ctx, system, prompt)
	m.mu.Lock()
	m.spent += cost
	m.mu.Unlock()
	return out, err
}

func (m *Meter) Spent() float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.spent
}

// Call records: the calls made under one context (one diagnosis), whatever else runs on the same model at the same
// time. The model's own log (NCalls / CallsSince) interleaves concurrent diagnoses; a record does not.
type callRecord struct {
	mu    sync.Mutex
	calls []contract.AICall
}

type callRecordKey struct{}

// WithCallRecord: a context whose model calls are recorded; the func returns them (in call order).
func WithCallRecord(ctx context.Context) (context.Context, func() []contract.AICall) {
	r := &callRecord{}
	return context.WithValue(ctx, callRecordKey{}, r), func() []contract.AICall {
		r.mu.Lock()
		defer r.mu.Unlock()
		return append([]contract.AICall(nil), r.calls...)
	}
}

// RecordCall adds a call to the context's record, if it has one (models other than CommandModel call it too).
func RecordCall(ctx context.Context, call contract.AICall) {
	if r, ok := ctx.Value(callRecordKey{}).(*callRecord); ok {
		r.mu.Lock()
		r.calls = append(r.calls, call)
		r.mu.Unlock()
	}
}
