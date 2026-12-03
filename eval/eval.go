// Package eval: measures the AI diagnoser on the synthetic SRE incident set (design §5: "test before
// trusting", per category).
//
// Each scored synthetic bundle (INC-1*, k3s faultlab; scored != false) is diagnosed through the real
// path — diagnose.Engine with the rule set and the AI diagnoser as its fallback — against the bundle
// source. The conclusion's category is compared with the dataset's ground truth.
//
// Category mapping: identity. The AI vocabulary (internal/ai.Categories) contains the dataset's
// root_cause_category vocabulary verbatim, so a conclusion is correct iff its category equals
// ground_truth.root_cause_category. The rule categories (hotspot, ..., external) have no
// counterpart in this dataset; concluding one of them is counted as incorrect. No conclusion counts
// as not correct (and is reported separately as an abstention, not mixed into precision).
//
// Every run is also exported to a ledger directory as case/v1 (the recorded queries + the overview
// excerpt) and outcome/v1, where Human = correct / incorrect comes from the ground truth. That label
// stands in for human confirmation in this demo only; in production a human gives it.
package eval

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/diagnose"
	"github.com/MIERAI/remedy-platform/internal/gate"
	"github.com/MIERAI/remedy-platform/internal/learn"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/rule"
	"github.com/MIERAI/remedy-platform/internal/source/bundle"
)

// Config of one evaluation run.
type Config struct {
	Dataset    string
	Model      port.Model // should also implement ai.Spender for cost accounting
	Rules      *rule.Set  // nil = empty set
	Limit      int        // 0 = all
	Only       []string   // incident ids to run (empty = all)
	Budget     float64    // USD; 0 = no limit
	Parallel   int        // default 4
	LedgerDir  string     // where case/v1 + outcome/v1 go ("" = not exported)
	MaxTurns   int
	MaxQueries int
	// HideSymptoms: ablation — drop the symptom text (alert wording) from what the model sees, to
	// check how much the conclusion rests on it rather than on the data.
	HideSymptoms bool
	// Tried: incident id → fixes "already tried" (a simulated second round: the model sees them the way a
	// re-diagnosis after a not-effective / mitigated fix would).
	Tried map[string][]contract.PreviousFix
	// Samples > 1: diagnose each incident up to Samples times, conclude only on a majority (ai.Vote).
	Samples  int
	Progress io.Writer
	Now      func() time.Time
}

// Item: one incident's result.
type Item struct {
	Incident        string                `json:"incident"`
	Truth           string                `json:"truth"`
	Predicted       string                `json:"predicted,omitempty"`
	Layer           contract.Layer        `json:"layer,omitempty"`
	Concluded       bool                  `json:"concluded"`
	Votes           []string              `json:"votes,omitempty"`
	Correct         bool                  `json:"correct"`
	Confidence      float64               `json:"confidence,omitempty"`
	Cause           string                `json:"cause,omitempty"`
	Reason          string                `json:"reason,omitempty"`
	ReportOnly      bool                  `json:"report_only"`
	Fix             string                `json:"fix,omitempty"` // plugin/op
	Turns           int                   `json:"turns"`
	Queries         int                   `json:"queries"`
	ProtocolErrors  int                   `json:"protocol_errors"`
	Attempts        int                   `json:"attempts"`
	RecheckFailures []ai.RecheckFailure   `json:"recheck_failures,omitempty"`
	Removed         int                   `json:"sanitizer_removed"`
	CostUSD         float64               `json:"cost_usd"`
	Seconds         float64               `json:"seconds"`
	Error           string                `json:"error,omitempty"`
	Hypotheses      []contract.Hypothesis `json:"hypotheses,omitempty"`
	RuleMatched     string                `json:"rule_matched,omitempty"`
}

// Result of a run.
type Result struct {
	Model        string    `json:"model"`
	StartedAt    time.Time `json:"started_at"`
	Dataset      string    `json:"dataset"`
	Skipped      []string  `json:"skipped,omitempty"` // scored:false
	NotRun       []string  `json:"not_run,omitempty"` // budget / limit
	Items        []Item    `json:"items"`
	TotalCost    float64   `json:"total_cost_usd"`
	Stopped      string    `json:"stopped,omitempty"` // why the run stopped early
	LedgerDir    string    `json:"ledger_dir,omitempty"`
	Gate         []GateRow `json:"gate,omitempty"`
	HideSymptoms bool      `json:"hide_symptoms,omitempty"`
	Samples      int       `json:"samples,omitempty"`
	Round2       []string  `json:"round2,omitempty"` // incidents run with simulated earlier fixes (Config.Tried)
}

// GateRow: what the accuracy gate says per category after this run's outcomes are in the ledger.
type GateRow struct {
	Category string         `json:"category"`
	Layer    contract.Layer `json:"layer"`
	Allow    bool           `json:"allow"`
	Reason   string         `json:"reason"`
}

// capture: wraps the AI diagnoser so the engine calls it as its fallback and we keep the full Run.
type capture struct {
	d interface {
		Run(context.Context, contract.Symptom) (*ai.Run, error)
	}
	last *ai.Run
}

func (c *capture) Diagnose(ctx context.Context, s contract.Symptom) (contract.Diagnosis, error) {
	r, err := c.d.Run(ctx, s)
	c.last = r
	if r == nil {
		return contract.Diagnosis{}, err
	}
	return r.Diagnosis, err
}

// Run evaluates.
func Run(ctx context.Context, cfg Config) (*Result, error) {
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	if cfg.Parallel <= 0 {
		cfg.Parallel = 4
	}
	set := cfg.Rules
	if set == nil {
		var err error
		if set, err = rule.NewSet(nil); err != nil {
			return nil, err
		}
	}
	bundles, err := bundle.LoadDir(cfg.Dataset) // INC-1* only; INC-0* never opened
	if err != nil {
		return nil, err
	}
	res := &Result{Model: cfg.Model.ID(), StartedAt: now().UTC(), Dataset: cfg.Dataset, LedgerDir: cfg.LedgerDir, HideSymptoms: cfg.HideSymptoms, Samples: cfg.Samples}
	for id := range cfg.Tried {
		res.Round2 = append(res.Round2, id)
	}
	sort.Strings(res.Round2)
	only := map[string]bool{}
	for _, id := range cfg.Only {
		only[id] = true
	}
	var todo []*bundle.Bundle
	for _, b := range bundles {
		if len(only) > 0 && !only[b.ID] {
			continue
		}
		if !b.Scored {
			res.Skipped = append(res.Skipped, b.ID)
			continue
		}
		if cfg.Limit > 0 && len(todo) >= cfg.Limit {
			res.NotRun = append(res.NotRun, b.ID)
			continue
		}
		todo = append(todo, b)
	}
	spent := func() float64 {
		if s, ok := cfg.Model.(ai.Spender); ok {
			return s.Spent()
		}
		return 0
	}
	start := spent()
	var ledger *learn.DirLedger
	if cfg.LedgerDir != "" {
		ledger = &learn.DirLedger{Dir: cfg.LedgerDir}
	}

	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, cfg.Parallel)
	perIncident := 0.0 // max observed cost per incident (budget estimate)
	inflight := 0
	stopped := ""
	for i, b := range todo {
		sem <- struct{}{}
		mu.Lock()
		if stopped == "" && cfg.Budget > 0 {
			est := 0.5 // before any incident finished: a conservative guess
			if perIncident > 0 {
				est = perIncident * 1.5
			}
			if spent()-start+float64(inflight+1)*est > cfg.Budget {
				stopped = fmt.Sprintf("预算 $%.2f 将被超出（已花 $%.2f，进行中 %d，每个约 $%.2f），停止", cfg.Budget, spent()-start, inflight, est)
			}
		}
		if stopped != "" {
			for _, rest := range todo[i:] {
				res.NotRun = append(res.NotRun, rest.ID)
			}
			mu.Unlock()
			<-sem
			break
		}
		inflight++
		mu.Unlock()
		wg.Add(1)
		go func(b *bundle.Bundle) {
			defer wg.Done()
			defer func() { <-sem }()
			it, oc, cs := one(ctx, cfg, set, b, now)
			mu.Lock()
			defer mu.Unlock()
			inflight--
			perIncident = max(perIncident, it.CostUSD)
			if strings.Contains(it.Error, ai.ErrBudget.Error()) {
				stopped = "模型预算用尽，停止"
			}
			if ledger != nil && it.Error == "" {
				if _, err := ledger.RecordOutcome(ctx, oc, cs); err != nil {
					it.Error = "ledger: " + err.Error()
				}
			}
			res.Items = append(res.Items, it)
			if cfg.Progress != nil {
				mark := "✗"
				if it.Correct {
					mark = "✓"
				}
				fmt.Fprintf(cfg.Progress, "%s %s truth=%s predicted=%s cost=$%.3f turns=%d %s\n", mark, it.Incident, it.Truth, orNone(it.Predicted), it.CostUSD, it.Turns, it.Error)
			}
		}(b)
	}
	wg.Wait()
	res.Stopped = stopped
	sort.Slice(res.Items, func(i, j int) bool { return res.Items[i].Incident < res.Items[j].Incident })
	res.TotalCost = spent() - start
	if ledger != nil {
		res.Gate = gateRows(ctx, *ledger, res.Items)
	}
	return res, nil
}

func orNone(s string) string {
	if s == "" {
		return "(无结论)"
	}
	return s
}

func one(ctx context.Context, cfg Config, set *rule.Set, b *bundle.Bundle, now func() time.Time) (Item, contract.Outcome, *contract.Case) {
	t0 := time.Now()
	overview := b.Overview()
	s := b.Symptom()
	if cfg.HideSymptoms {
		var keep []string
		for _, l := range strings.Split(overview, "\n") {
			if !strings.HasPrefix(l, "symptom:") {
				keep = append(keep, l)
			}
		}
		overview = strings.Join(keep, "\n")
		s.Summary = "(not given)"
	}
	if t := cfg.Tried[b.ID]; len(t) > 0 {
		js, _ := json.Marshal(t)
		ann := map[string]string{contract.AnnotationTried: string(js)}
		for k, v := range s.Annotations {
			ann[k] = v
		}
		s.Annotations = ann
	}
	model := cfg.Model
	if c, ok := cfg.Model.(interface {
		port.Model
		ai.Coster
	}); ok {
		model = &ai.Meter{M: c} // per-incident cost under parallelism
	}
	d := &ai.Diagnoser{
		Model:      model,
		Sources:    ai.SourceMap{bundle.SourceName: b.Source()},
		Allowed:    []string{bundle.SourceName},
		Docs:       func(contract.Symptom) map[string]string { return map[string]string{"overview": overview} },
		MaxTurns:   cfg.MaxTurns,
		MaxQueries: cfg.MaxQueries,
	}
	cp := &capture{d: d}
	if cfg.Samples > 1 {
		cp.d = &ai.Vote{D: d, K: cfg.Samples}
	}
	// The engine gates fallback conclusions; in eval nothing is ever opened, so no gate here: the
	// gate's verdict over the exported ledger is reported separately (Result.Gate).
	eng := &diagnose.Engine{Rules: set, Sources: ai.SourceMap{bundle.SourceName: b.Source()}, Fallback: cp}
	truth := b.Truth().Category
	it := Item{Incident: b.ID, Truth: truth}
	diag, _, err := eng.Trace(ctx, s)
	if r := cp.last; r != nil {
		it.Turns, it.Queries, it.ProtocolErrors, it.Attempts = r.Turns, r.Queries, r.ProtocolErrors, r.Attempts
		it.RecheckFailures, it.Removed, it.CostUSD = r.RecheckFailures, len(r.Removed), r.CostUSD
		it.Votes = r.Votes
	}
	it.Seconds = time.Since(t0).Seconds()
	if err != nil {
		it.Error = err.Error()
		return it, contract.Outcome{}, nil
	}
	if diag.By == "rule" {
		it.RuleMatched = diag.Rule
	}
	it.Reason, it.ReportOnly, it.Hypotheses = diag.Reason, diag.ReportOnly, diag.Hypotheses
	if diag.Fix != nil {
		it.Fix = diag.Fix.Plugin + "/" + diag.Fix.Op
	}
	human := "unknown"
	if c := diag.Conclusion; c != nil {
		it.Concluded, it.Predicted, it.Layer, it.Confidence, it.Cause = true, c.Category, c.Layer, c.Confidence, c.Cause
		it.Correct = c.Category == truth
		human = "incorrect"
		if it.Correct {
			human = "correct"
		}
	}
	at := now().UTC()
	oc := contract.Outcome{
		Schema:   contract.SchemaOutcome,
		Incident: b.ID,
		Category: it.Predicted,
		Layer:    it.Layer,
		By:       diag.By,
		Model:    diag.Model,
		State:    contract.OutcomeReportOnly,
		Human:    human,
		Note: fmt.Sprintf("eval(model %s): human 标注由数据集 ground truth 代替（演示用，非真人确认）；truth=%s",
			cfg.Model.ID(), truth),
		At: at,
	}
	var cs *contract.Case
	if diag.By == "ai" {
		rec := map[string]contract.Recorded{}
		if cp.last != nil {
			rec = cp.last.Recorded
		}
		cs = &contract.Case{
			Schema:   contract.SchemaCase,
			ID:       b.ID,
			Note:     fmt.Sprintf("AI 诊断记录（model %s, %s）；数据集 ground truth=%s（只在 note 中，不进 labels）", cfg.Model.ID(), at.Format(time.RFC3339), truth),
			Symptom:  s,
			Recorded: rec,
			Docs:     map[string]string{"overview": overview},
			Expect:   contract.CaseExpect{NoMatch: true}, // no rule matched; the AI diagnosed it
		}
	}
	return it, oc, cs
}

func gateRows(ctx context.Context, l learn.DirLedger, items []Item) []GateRow {
	g := &gate.Accuracy{Ledger: l}
	seen := map[string]bool{}
	var rows []GateRow
	for _, it := range items {
		if !it.Concluded || seen[it.Predicted+string(it.Layer)] {
			continue
		}
		seen[it.Predicted+string(it.Layer)] = true
		ok, why, err := g.Allow(ctx, it.Predicted, it.Layer, "ai")
		if err != nil {
			why = err.Error()
		}
		rows = append(rows, GateRow{Category: it.Predicted, Layer: it.Layer, Allow: ok, Reason: why})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Category < rows[j].Category })
	return rows
}
