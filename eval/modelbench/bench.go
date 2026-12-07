package modelbench

import (
	"context"
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"sync"
	"time"
)

// Config selects what to measure. Zero values are replaced by Defaults.
type Config struct {
	LongSizes   []int  // long-input sizes in tokens (approximate; actual prompt_tokens is reported)
	Repeats     int    // repeats per speed measurement
	GenTokens   int    // max_tokens of the short-input / long-output prompt
	Concurrency []int  // parallel levels for the concurrency probe
	CacheTokens int    // input size of the prompt-caching hint (0 = skip)
	MaxTokens   int    // hard cap of total tokens (prompt + completion) over the whole run
	MaxRequests int    // hard cap of requests over the whole run
	Thinking    string // "auto": measure with the reasoning-off switch the probe found; "default": send no switch
	Skip        map[string]bool
	Seed        int64
}

// Defaults returns the default configuration.
func Defaults() Config {
	return Config{
		LongSizes: []int{2000, 8000, 20000}, Repeats: 3, GenTokens: 256, Concurrency: []int{1, 2, 4, 8},
		CacheTokens: 8000, MaxTokens: 200000, MaxRequests: 60, Thinking: "auto",
	}
}

const maxParallel = 32

// Stat is median / min / max of a series.
type Stat struct {
	N      int     `json:"n"`
	Median float64 `json:"median"`
	Min    float64 `json:"min"`
	Max    float64 `json:"max"`
}

func stat(v []float64) Stat {
	if len(v) == 0 {
		return Stat{}
	}
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	m := s[len(s)/2]
	if len(s)%2 == 0 {
		m = (s[len(s)/2-1] + s[len(s)/2]) / 2
	}
	return Stat{N: len(s), Median: m, Min: s[0], Max: s[len(s)-1]}
}

// SpeedRow is one speed measurement (short prompt / long output, or one long-input size).
type SpeedRow struct {
	Name         string `json:"name"`
	PromptTokens Stat   `json:"prompt_tokens"`
	CompTokens   Stat   `json:"completion_tokens"`
	TTFTms       Stat   `json:"ttft_ms"`
	GenTokPerSec Stat   `json:"gen_tokens_per_sec"`
	PrefillTPS   Stat   `json:"prefill_tokens_per_sec"` // prompt tokens over TTFT
	Runs         int    `json:"runs"`
	Failed       int    `json:"failed"`
	Skipped      string `json:"skipped,omitempty"`
	Counted      bool   `json:"tokens_counted_not_reported"` // no usage block: completion tokens are counted deltas
	Error        string `json:"error,omitempty"`
}

// ThinkRow is one reasoning switch probe.
type ThinkRow struct {
	Switch    string `json:"switch"`
	Verdict   string `json:"verdict"` // off | still-thinks | rejected | baseline | not-reasoning | skipped
	Reasoning int    `json:"reasoning_tokens"`
	CompToks  int    `json:"completion_tokens"`
	Status    int    `json:"status"`
	Note      string `json:"note,omitempty"`
}

// ConcRow is one parallelism level.
type ConcRow struct {
	Parallel    int            `json:"parallel"`
	OK          int            `json:"ok"`
	Statuses    map[string]int `json:"statuses"`
	LatencyMs   Stat           `json:"latency_ms"`
	TTFTms      Stat           `json:"ttft_ms"`
	Growth      float64        `json:"latency_growth_vs_1"`
	RetryAfters []string       `json:"retry_after,omitempty"`
	Skipped     string         `json:"skipped,omitempty"`
}

// CacheRow is the prompt-caching hint.
type CacheRow struct {
	PromptTokens int     `json:"prompt_tokens"`
	FirstTTFTms  float64 `json:"first_ttft_ms"`
	SecondTTFT   float64 `json:"second_ttft_ms"`
	Ratio        float64 `json:"second_over_first"`
	CachedTokens int     `json:"cached_tokens_reported"`
	Hint         string  `json:"hint"` // likely | unlikely | unknown
	Skipped      string  `json:"skipped,omitempty"`
}

// Report is the full result. It never holds the key.
type Report struct {
	Endpoint    string     `json:"endpoint"`
	Model       string     `json:"model"`
	Started     time.Time  `json:"started"`
	Thinking    string     `json:"thinking_mode_used"` // what the speed numbers were measured with
	OffSwitch   string     `json:"off_switch,omitempty"`
	Speed       []SpeedRow `json:"speed"`
	Think       []ThinkRow `json:"thinking_probe"`
	Concurrency []ConcRow  `json:"concurrency"`
	Cache       *CacheRow  `json:"cache,omitempty"`
	TotalTokens int        `json:"total_tokens"`
	TokenCap    int        `json:"token_cap"`
	Requests    int        `json:"requests"`
	RequestCap  int        `json:"request_cap"`
	CapReached  bool       `json:"cap_reached"`
	Notes       []string   `json:"notes,omitempty"`
}

// budget enforces the token and request caps across goroutines.
type budget struct {
	mu            sync.Mutex
	tokens, reqs  int
	maxTok, maxRq int
	hit           bool
}

// take reserves est tokens and one request; false if either cap would be exceeded.
func (b *budget) take(est int) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.reqs+1 > b.maxRq || b.tokens+est > b.maxTok {
		b.hit = true
		return false
	}
	b.reqs++
	b.tokens += est
	return true
}

func (b *budget) settle(est, actual int) {
	b.mu.Lock()
	b.tokens += actual - est
	b.mu.Unlock()
}

type runner struct {
	c   *Client
	cfg Config
	b   *budget
	rng *rand.Rand
	mu  sync.Mutex
	// charsPerTok is calibrated from usage as calls come back.
	charsPerTok float64
	extra       map[string]any // reasoning-off switch used for measurements
}

func (r *runner) nonce() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return fmt.Sprintf("%08x", r.rng.Uint32())
}

// call runs one request under the budget; ok=false if the budget refused it.
func (r *runner) call(ctx context.Context, rq Request, estPrompt int) (Result, bool) {
	est := estPrompt + rq.MaxTokens
	if !r.b.take(est) {
		return Result{}, false
	}
	res := r.c.Do(ctx, rq, estPrompt)
	r.b.settle(est, res.PromptTokens+res.CompTokens)
	return res, true
}

// logText builds synthetic log-like text of about tokens tokens, unique per nonce.
func (r *runner) logText(tokens int, nonce string) string {
	r.mu.Lock()
	cpt := r.charsPerTok
	r.mu.Unlock()
	want := int(float64(tokens) * cpt)
	var sb strings.Builder
	fmt.Fprintf(&sb, "Session %s. Application log excerpt follows.\n", nonce)
	svcs := []string{"api", "worker", "report", "web"}
	lvls := []string{"INFO", "INFO", "INFO", "WARN", "ERROR"}
	rng := rand.New(rand.NewSource(int64(len(nonce)) + int64(tokens)))
	for i := 0; sb.Len() < want; i++ {
		fmt.Fprintf(&sb, "2026-01-01T%02d:%02d:%02d.%03dZ %s svc-%s req=%08x method=GET path=/items/%d status=%d dur_ms=%d\n",
			(i/3600)%24, (i/60)%60, i%60, rng.Intn(1000), lvls[rng.Intn(len(lvls))], svcs[rng.Intn(len(svcs))],
			rng.Uint32(), rng.Intn(9999), []int{200, 200, 200, 404, 500}[rng.Intn(5)], rng.Intn(900))
	}
	sb.WriteString("\nQuestion: how many lines above have level ERROR? Reply with just a number.")
	return sb.String()
}

func (r *runner) calibrate(chars int, res Result) {
	if res.FromUsage && res.PromptTokens > 100 {
		r.mu.Lock()
		r.charsPerTok = float64(chars) / float64(res.PromptTokens)
		r.mu.Unlock()
	}
}

func (r *runner) estTokens(prompt string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return int(float64(len(prompt)) / r.charsPerTok)
}

const genPrompt = "List as many distinct short facts about the ocean as you can, one per line, numbered. Do not stop early."

// Run executes the benchmark.
func Run(ctx context.Context, c *Client, cfg Config) *Report {
	d := Defaults()
	if len(cfg.LongSizes) == 0 && !cfg.Skip["long"] {
		cfg.LongSizes = d.LongSizes
	}
	if cfg.Repeats <= 0 {
		cfg.Repeats = d.Repeats
	}
	if cfg.GenTokens <= 0 {
		cfg.GenTokens = d.GenTokens
	}
	if len(cfg.Concurrency) == 0 {
		cfg.Concurrency = d.Concurrency
	}
	if cfg.MaxTokens <= 0 {
		cfg.MaxTokens = d.MaxTokens
	}
	if cfg.MaxRequests <= 0 {
		cfg.MaxRequests = d.MaxRequests
	}
	if cfg.Thinking == "" {
		cfg.Thinking = d.Thinking
	}
	seed := cfg.Seed
	if seed == 0 {
		seed = time.Now().UnixNano()
	}
	r := &runner{c: c, cfg: cfg, b: &budget{maxTok: cfg.MaxTokens, maxRq: cfg.MaxRequests},
		rng: rand.New(rand.NewSource(seed)), charsPerTok: 1.8}
	rep := &Report{Endpoint: c.Endpoint(), Model: c.Model, Started: time.Now().UTC(), TokenCap: cfg.MaxTokens, RequestCap: cfg.MaxRequests}

	if !cfg.Skip["think"] {
		rep.Think, rep.OffSwitch, r.extra = r.probeThinking(ctx)
	}
	rep.Thinking = "default (no switch sent)"
	if cfg.Thinking == "auto" && r.extra != nil {
		rep.Thinking = "off via " + rep.OffSwitch
	} else {
		r.extra = nil
	}
	if !cfg.Skip["speed"] {
		rep.Speed = append(rep.Speed, r.genSpeed(ctx))
	}
	if !cfg.Skip["long"] {
		for _, n := range cfg.LongSizes {
			rep.Speed = append(rep.Speed, r.longSpeed(ctx, n))
		}
	}
	if !cfg.Skip["conc"] {
		rep.Concurrency = r.concurrency(ctx)
	}
	if !cfg.Skip["cache"] && cfg.CacheTokens > 0 {
		rep.Cache = r.cache(ctx, cfg.CacheTokens)
	}
	rep.TotalTokens, rep.Requests, rep.CapReached = r.b.tokens, r.b.reqs, r.b.hit
	if r.b.hit {
		rep.Notes = append(rep.Notes, "a token or request cap was reached; some measurements were skipped")
	}
	return rep
}

func (r *runner) speedRow(name string, results []Result, refused bool) SpeedRow {
	row := SpeedRow{Name: name}
	var pt, ct, ttft, gen, pre []float64
	for _, x := range results {
		row.Runs++
		if !x.OK() {
			row.Failed++
			if row.Error == "" {
				row.Error = fmt.Sprintf("HTTP %d %s", x.Status, x.Err)
			}
			continue
		}
		pt = append(pt, float64(x.PromptTokens))
		ct = append(ct, float64(x.CompTokens))
		ttft = append(ttft, ms(x.TTFT))
		if x.TokensPerSec > 0 {
			gen = append(gen, x.TokensPerSec)
		}
		if x.TTFT > 0 && x.PromptTokens >= 500 { // short prompts say nothing about prefill speed
			pre = append(pre, float64(x.PromptTokens)/x.TTFT.Seconds())
		}
		if !x.FromUsage {
			row.Counted = true
		}
	}
	row.PromptTokens, row.CompTokens, row.TTFTms = stat(pt), stat(ct), stat(ttft)
	row.GenTokPerSec, row.PrefillTPS = stat(gen), stat(pre)
	if refused {
		row.Skipped = "token/request cap reached"
	}
	return row
}

func (r *runner) genSpeed(ctx context.Context) SpeedRow {
	var rs []Result
	refused := false
	for i := 0; i < r.cfg.Repeats; i++ {
		p := genPrompt + " (" + r.nonce() + ")"
		res, ok := r.call(ctx, Request{Prompt: p, MaxTokens: r.cfg.GenTokens, Extra: r.extra}, len(p)/3)
		if !ok {
			refused = true
			break
		}
		rs = append(rs, res)
	}
	return r.speedRow("short in / long out", rs, refused)
}

func (r *runner) longSpeed(ctx context.Context, n int) SpeedRow {
	var rs []Result
	refused := false
	for i := 0; i < r.cfg.Repeats; i++ {
		p := r.logText(n, r.nonce())
		res, ok := r.call(ctx, Request{Prompt: p, MaxTokens: 32, Extra: r.extra}, r.estTokens(p))
		if !ok {
			refused = true
			break
		}
		r.calibrate(len(p), res)
		rs = append(rs, res)
		if res.Status == 400 || res.Status == 413 { // context too long: repeating will not help
			break
		}
	}
	return r.speedRow(fmt.Sprintf("long in ~%dk", n/1000), rs, refused)
}

type variant struct {
	name  string
	extra map[string]any
}

var switches = []variant{
	{"reasoning_effort=none", map[string]any{"reasoning_effort": "none"}},
	{"enable_thinking=false", map[string]any{"enable_thinking": false}},
	{"chat_template_kwargs.enable_thinking=false", map[string]any{"chat_template_kwargs": map[string]any{"enable_thinking": false}}},
	{"thinking.type=disabled", map[string]any{"thinking": map[string]any{"type": "disabled"}}},
}

const thinkPrompt = "What is 17 * 23? Reason step by step, then give the final answer."

func thinks(x Result) bool { return x.ReasonTokens > 0 || x.SawReasoning }

func (r *runner) probeThinking(ctx context.Context) (rows []ThinkRow, off string, extra map[string]any) {
	const mt = 400
	base, ok := r.call(ctx, Request{Prompt: thinkPrompt, MaxTokens: mt}, len(thinkPrompt)/3)
	if !ok {
		return []ThinkRow{{Switch: "(none: baseline)", Verdict: "skipped", Note: "cap reached"}}, "", nil
	}
	b := ThinkRow{Switch: "(none: baseline)", Reasoning: base.ReasonTokens, CompToks: base.CompTokens, Status: base.Status}
	switch {
	case !base.OK():
		b.Verdict, b.Note = "rejected", base.Err
		return append(rows, b), "", nil
	case thinks(base):
		b.Verdict = "baseline"
		b.Note = "reasoning on by default"
	default:
		b.Verdict = "not-reasoning"
		b.Note = "no reasoning seen by default (hidden reasoning cannot be detected without usage details or a reasoning field)"
		return append(rows, b), "", nil
	}
	rows = append(rows, b)
	for _, v := range switches {
		x, ok := r.call(ctx, Request{Prompt: thinkPrompt, MaxTokens: mt, Extra: v.extra}, len(thinkPrompt)/3)
		row := ThinkRow{Switch: v.name, Reasoning: x.ReasonTokens, CompToks: x.CompTokens, Status: x.Status}
		switch {
		case !ok:
			row.Verdict, row.Note = "skipped", "cap reached"
		case !x.OK():
			row.Verdict, row.Note = "rejected", x.Err
		case thinks(x):
			row.Verdict = "still-thinks"
		default:
			row.Verdict = "off"
			if !x.HasDetails {
				row.Note = "no reasoning field seen; usage has no reasoning_tokens detail"
			}
			if off == "" {
				off, extra = v.name, v.extra
			}
		}
		rows = append(rows, row)
	}
	return rows, off, extra
}

func (r *runner) concurrency(ctx context.Context) []ConcRow {
	var rows []ConcRow
	var base float64
	stopped := ""
	for _, n := range r.cfg.Concurrency {
		if n < 1 {
			continue
		}
		if n > maxParallel {
			n = maxParallel
		}
		row := ConcRow{Parallel: n, Statuses: map[string]int{}}
		if stopped != "" {
			row.Skipped = stopped
			rows = append(rows, row)
			continue
		}
		res := make([]Result, n)
		done := make([]bool, n)
		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			p := "Say hello in five words. (" + r.nonce() + ")"
			wg.Add(1)
			go func(i int, p string) {
				defer wg.Done()
				res[i], done[i] = r.call(ctx, Request{Prompt: p, MaxTokens: 32, Extra: r.extra}, len(p)/3)
			}(i, p)
		}
		wg.Wait()
		var lat, ttft []float64
		for i, x := range res {
			if !done[i] {
				row.Statuses["skipped"]++
				continue
			}
			code := fmt.Sprint(x.Status)
			if x.Status == 0 {
				code = "error"
			}
			row.Statuses[code]++
			if x.RetryAfter != "" {
				row.RetryAfters = append(row.RetryAfters, x.RetryAfter)
			}
			if x.OK() {
				row.OK++
				lat = append(lat, ms(x.Total))
				ttft = append(ttft, ms(x.TTFT))
			}
			if x.Status == 429 || x.Status >= 500 {
				stopped = "stopped after rate limiting / server errors at a lower level"
			}
		}
		row.LatencyMs, row.TTFTms = stat(lat), stat(ttft)
		if base == 0 && row.LatencyMs.Median > 0 {
			base = row.LatencyMs.Median
		}
		if base > 0 {
			row.Growth = row.LatencyMs.Median / base
		}
		rows = append(rows, row)
	}
	return rows
}

func (r *runner) cache(ctx context.Context, n int) *CacheRow {
	p := r.logText(n, r.nonce())
	est := r.estTokens(p)
	a, ok1 := r.call(ctx, Request{Prompt: p, MaxTokens: 8, Extra: r.extra}, est)
	if !ok1 || !a.OK() {
		return &CacheRow{Hint: "unknown", Skipped: "first request did not complete"}
	}
	b, ok2 := r.call(ctx, Request{Prompt: p, MaxTokens: 8, Extra: r.extra}, est)
	if !ok2 || !b.OK() {
		return &CacheRow{PromptTokens: a.PromptTokens, Hint: "unknown", Skipped: "second request did not complete"}
	}
	row := &CacheRow{PromptTokens: a.PromptTokens, FirstTTFTms: ms(a.TTFT),
		SecondTTFT: ms(b.TTFT), CachedTokens: b.CachedTokens}
	if row.FirstTTFTms > 0 {
		row.Ratio = row.SecondTTFT / row.FirstTTFTms
	}
	switch {
	case b.CachedTokens > 0 || (row.Ratio > 0 && row.Ratio < 0.6):
		row.Hint = "likely"
	case row.Ratio >= 0.85:
		row.Hint = "unlikely"
	default:
		row.Hint = "unknown"
	}
	return row
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
