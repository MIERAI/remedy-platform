package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/decide"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/source/toolreplay"
)

func init() {
	register("cobench", "在 Cloud-OpsBench 格式的案例上跑 AI 诊断(只读回放录下的工具输出; --bench ROOT --cases LIST --answer-format FILE --out DIR)", runCobench)
}

// cobenchCase: one case's record (the answer key is read by this runner only, never shown to the model). The JSON
// shape is the scorer contract of the research scripts (truth, accepted, extra, tokens_in, ...): keep it.
type cobenchCase struct {
	ID         string               `json:"id"`
	Truth      map[string]string    `json:"truth"`
	Accepted   bool                 `json:"accepted"`
	Extra      map[string]string    `json:"extra,omitempty"`
	Conclusion *contract.Conclusion `json:"conclusion,omitempty"`
	Reason     string               `json:"reason,omitempty"`
	Turns      int                  `json:"turns"`
	Queries    int                  `json:"queries"`
	Attempts   int                  `json:"attempts"`
	Recheck    int                  `json:"recheck_failures"`
	Protocol   int                  `json:"protocol_errors"`
	Calls      int                  `json:"model_calls"`
	TokensIn   int                  `json:"tokens_in"`
	TokensOut  int                  `json:"tokens_out"`
	Seconds    float64              `json:"seconds"`
	ToolCalls  []string             `json:"tool_calls"`
	Error      string               `json:"error,omitempty"`
	NodeDoc    string               `json:"node_doc,omitempty"` // the node_components document given (--node-expert, or the node expert applied)
	Domain     *ai.DomainRecord     `json:"domain,omitempty"`   // domain diagnosis: triage and the experts applied (--domain / --all-experts / --node-expert)
	Run        *ai.Run              `json:"run,omitempty"`
}

// cobenchOpts: the run's settings (every case).
type cobenchOpts struct {
	fields               []ai.ExtraField
	task                 string
	maxTurns, maxQueries int
	reminder, nodeExpert bool
	disc                 *ai.Discrimination
	discMode             string
	codePath             bool
	domain               *cobenchDomain // nil = off
}

// cobenchFlags: the parsed command line.
type cobenchFlags struct {
	bench, cases, model, modelCmd, out string
	limit, parallel                    int
	timeout                            time.Duration
	discFile, domainChecklist          string
	opts                               cobenchOpts
}

// parseCobench: flags → settings (reads the answer format and the checklists; checks the switch combinations).
func parseCobench(args []string) (*cobenchFlags, error) {
	fs := flag.NewFlagSet("cobench", flag.ContinueOnError)
	bench := fs.String("bench", "", "Cloud-OpsBench 根目录(含 benchmark/)")
	cases := fs.String("cases", "", "案例列表文件, 每行 <system>/<category>/<id>")
	format := fs.String("answer-format", "", "答案格式说明文件(JSON: {\"fields\":[{\"name\":..,\"desc\":..}], \"task\":\"..%s..%s..\"})")
	model := fs.String("model", "", "模型 id")
	modelCmd := fs.String("model-cmd", "", "模型命令(按空白切分; 追加 --model ID, 系统提示用 --system)")
	out := fs.String("out", "", "结果目录")
	limit := fs.Int("limit", 0, "最多跑几道(0 = 全部)")
	parallel := fs.Int("parallel", 4, "并行数")
	maxTurns := fs.Int("max-turns", 12, "每道题最多轮数")
	maxQueries := fs.Int("max-queries", 24, "每道题最多查询数")
	timeout := fs.Duration("timeout", 5*time.Minute, "每次模型调用的超时")
	reminder := fs.Bool("extra-reminder", false, "结论被接受但答案字段没写全时, 让模型补写一次(默认关)")
	nodeExpert := fs.Bool("node-expert", false, "节点和控制面专家(默认关): 平台读各节点组件状态作为文档 node_components, 提示词加读法和命名")
	discFile := fs.String("discriminate", "", "相近故障区分清单(YAML, 如 eval/discriminate/k8s-lookalike.yaml; 空 = 关)")
	discMode := fs.String("discriminate-mode", ai.DiscriminatePrompt, "清单怎么给模型: prompt | gate | both")
	codePath := fs.Bool("code-path", false, "读代码定位代码缺陷(默认关): 源码按行号分页/整个服务一起搜, 提示里加「代码缺陷还是资源问题」的区分")
	domainOn := fs.Bool("domain", false, "领域诊断(默认关): 平台先分诊(不调模型), 只用分到的领域的专家(节点/相近故障三组/代码); 要 --domain-checklist")
	allExperts := fs.Bool("all-experts", false, "全部专家都开、不分诊(和 --domain 对照); 要 --domain-checklist")
	domainChecklist := fs.String("domain-checklist", "", "相近故障专家用的清单文件(如 eval/discriminate/k8s-lookalike.yaml; 门控模式)")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if *bench == "" || *cases == "" || *format == "" || *model == "" || *modelCmd == "" || *out == "" {
		return nil, errors.New("usage: remedy cobench --bench ROOT --cases LIST --answer-format FILE --model ID --model-cmd CMD --out DIR")
	}
	f := &cobenchFlags{bench: *bench, cases: *cases, model: *model, modelCmd: *modelCmd, out: *out, limit: *limit, parallel: *parallel,
		timeout: *timeout, discFile: *discFile, domainChecklist: *domainChecklist,
		opts: cobenchOpts{maxTurns: *maxTurns, maxQueries: *maxQueries, reminder: *reminder, nodeExpert: *nodeExpert,
			discMode: *discMode, codePath: *codePath}}
	var af struct {
		Fields []ai.ExtraField `json:"fields"`
		Task   string          `json:"task"`
	}
	b, err := os.ReadFile(*format)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &af); err != nil {
		return nil, fmt.Errorf("--answer-format: %w", err)
	}
	f.opts.fields, f.opts.task = af.Fields, af.Task
	if *domainOn || *allExperts {
		if *domainOn && *allExperts {
			return nil, errors.New("--domain and --all-experts are two arms of one comparison: pick one")
		}
		if *nodeExpert || *discFile != "" || *codePath {
			return nil, errors.New("--domain / --all-experts bring their own experts: not with --node-expert, --discriminate or --code-path")
		}
		if *domainChecklist == "" {
			return nil, errors.New("--domain / --all-experts need --domain-checklist (the look-alike experts' checklists)")
		}
		c, err := ai.LoadDiscrimination(*domainChecklist)
		if err != nil {
			return nil, err
		}
		f.opts.domain = &cobenchDomain{routed: *domainOn, checklist: c}
	}
	if *discFile != "" {
		switch *discMode {
		case ai.DiscriminatePrompt, ai.DiscriminateGate, ai.DiscriminateBoth:
		default:
			return nil, fmt.Errorf("--discriminate-mode %q: prompt | gate | both", *discMode)
		}
		if f.opts.disc, err = ai.LoadDiscrimination(*discFile); err != nil {
			return nil, err
		}
	}
	return f, nil
}

func runCobench(args []string) error {
	f, err := parseCobench(args)
	if err != nil {
		return err
	}
	o := f.opts
	lb, err := os.ReadFile(f.cases)
	if err != nil {
		return err
	}
	ids := strings.Fields(string(lb))
	if f.limit > 0 && len(ids) > f.limit {
		ids = ids[:f.limit]
	}
	m, err := ai.NewCommandModel(ai.ModelConfig{ID: f.model, Command: append(strings.Fields(f.modelCmd), "--model", f.model), SystemFlag: "--system", Timeout: f.timeout})
	if err != nil {
		return err
	}
	defer m.Close()
	if err := os.MkdirAll(f.out, 0o755); err != nil {
		return err
	}
	sem := make(chan struct{}, max(1, f.parallel))
	var wg sync.WaitGroup
	var mu sync.Mutex
	results := make([]cobenchCase, len(ids))
	t0 := time.Now()
	for i, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			r := cobenchOne(context.Background(), f.bench, id, m, o)
			js, _ := json.MarshalIndent(r, "", "  ")
			_ = os.WriteFile(filepath.Join(f.out, strings.ReplaceAll(id, "/", "_")+".json"), append(js, '\n'), 0o644)
			mu.Lock()
			results[i] = r
			fmt.Fprintf(os.Stderr, "[%s] %s accepted=%v extra=%v tokens=%d/%d %.0fs %s\n", time.Since(t0).Round(time.Second), id, r.Accepted, r.Extra, r.TokensIn, r.TokensOut, r.Seconds, r.Error)
			mu.Unlock()
		}()
	}
	wg.Wait()
	sum := cobenchSummary(results)
	sum["wall_seconds"] = time.Since(t0).Seconds()
	sum["model"] = f.model
	sum["max_turns"], sum["max_queries"] = o.maxTurns, o.maxQueries
	sum["extra_reminder"] = o.reminder
	if o.nodeExpert {
		sum["node_expert"] = true
	}
	if o.disc != nil {
		sum["discriminate"], sum["discriminate_mode"] = f.discFile, o.discMode
	}
	if o.codePath {
		sum["code_path"] = true
	}
	if o.domain != nil {
		sum["domain"] = map[string]any{"routed": o.domain.routed, "checklist": f.domainChecklist, "experts": cobenchExpertNames}
		sum["domain_experts_applied"] = cobenchDomainSummary(results)
	}
	js, _ := json.MarshalIndent(sum, "", "  ")
	if err := os.WriteFile(filepath.Join(f.out, "summary.json"), append(js, '\n'), 0o644); err != nil {
		return err
	}
	fmt.Println(string(js))
	return nil
}

// cobenchDiagnoser: the diagnoser of one case (task document, replay source, the switches of o). r receives the
// documents the experts read (NodeDoc).
func cobenchDiagnoser(m port.Model, src *toolreplay.Source, ns, task string, o cobenchOpts, r *cobenchCase) *ai.Diagnoser {
	src.CodePath = o.codePath
	docs := map[string]string{"task": task}
	d := &ai.Diagnoser{
		Model:         m,
		Sources:       ai.SourceMap{toolreplay.SourceName: src},
		Allowed:       []string{toolreplay.SourceName},
		Docs:          func(contract.Symptom) map[string]string { return docs },
		MaxTurns:      o.maxTurns,
		MaxQueries:    o.maxQueries,
		MaxExprLen:    600,
		Vocab:         decide.VocabV02,
		ExtraFields:   o.fields,
		ExtraReminder: o.reminder,
	}
	if o.disc != nil {
		d.Discriminate, d.DiscriminateMode = o.disc, o.discMode
	}
	if o.nodeExpert {
		// The node expert alone, always applied (no triage): its section, vocabulary v0.3 (the place node_component)
		// and the node_components document.
		d.Domain = &ai.DomainExperts{Experts: []ai.Expert{cobenchNodeExpert(src, r)}}
	}
	if o.domain != nil {
		d.Domain = o.domain.experts(src, ns, r)
		d.DiscriminateMode = ai.DiscriminateGate // the look-alike experts' checklists, as item 3 measured them
	}
	return d
}

func cobenchOne(ctx context.Context, bench, id string, m port.Model, o cobenchOpts) cobenchCase {
	t0 := time.Now()
	r := cobenchCase{ID: id}
	dir := filepath.Join(bench, "benchmark", filepath.FromSlash(id))
	var meta struct {
		Namespace string            `json:"namespace"`
		Query     string            `json:"query"`
		Result    map[string]string `json:"result"`
	}
	b, err := os.ReadFile(filepath.Join(dir, "metadata.json"))
	if err == nil {
		err = json.Unmarshal(b, &meta)
	}
	if err != nil {
		r.Error = err.Error()
		return r
	}
	r.Truth = meta.Result // kept by the runner; the model never sees it
	src, err := toolreplay.Load(dir, meta.Namespace)
	if err != nil {
		r.Error = err.Error()
		return r
	}
	s := contract.Symptom{
		Schema: contract.SchemaSymptom, ID: "cob-" + strings.ReplaceAll(id, "/", "-"), Kind: "custom",
		Target: contract.Target{Kind: "namespace", Namespace: meta.Namespace, Name: meta.Namespace},
		Source: "manual", StartsAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		Summary: meta.Query,
	}
	d := cobenchDiagnoser(m, src, meta.Namespace, fmt.Sprintf(o.task, meta.Namespace, meta.Query), o, &r)
	cctx, calls := ai.WithCallRecord(ctx)
	run, err := d.Run(cctx, s)
	for _, c := range calls() {
		r.Calls++
		r.TokensIn += c.TokensIn
		r.TokensOut += c.TokensOut
	}
	r.Seconds = time.Since(t0).Seconds()
	r.ToolCalls = src.Calls
	if err != nil {
		r.Error = err.Error()
	}
	if run == nil {
		return r
	}
	r.Run = run
	r.Domain = run.Domain
	r.Extra = run.Extra
	r.Conclusion = run.Diagnosis.Conclusion
	r.Accepted = run.Diagnosis.Conclusion != nil
	r.Reason = run.Diagnosis.Reason
	r.Turns, r.Queries, r.Attempts, r.Recheck, r.Protocol = run.Turns, run.Queries, run.Attempts, len(run.RecheckFailures), run.ProtocolErrors
	return r
}

// cobenchSummary: the run's scores (strict = only accepted conclusions count; lenient = the extra fields as last
// stated) and costs. culpritToBench / norm: cobench_diffdx.go.
func cobenchSummary(rs []cobenchCase) map[string]any {
	type cnt struct{ CA, FA, JRA int }
	var strict, lenient cnt
	var culpritCA, accepted, ran, tin, tout, calls, queries int
	var secs float64
	byType := map[string][2]int{} // truth root cause → [n, strict JRA]
	for _, r := range rs {
		if r.Truth == nil || r.Error != "" && r.Run == nil {
			continue
		}
		ran++
		tin += r.TokensIn
		tout += r.TokensOut
		calls += r.Calls
		queries += r.Queries
		secs += r.Seconds
		ca := r.Extra != nil && norm(r.Extra["benchmark_object"]) == norm(r.Truth["fault_object"])
		fa := r.Extra != nil && norm(r.Extra["benchmark_root_cause"]) == norm(r.Truth["root_cause"])
		add := func(c *cnt) {
			if ca {
				c.CA++
			}
			if fa {
				c.FA++
			}
			if ca && fa {
				c.JRA++
			}
		}
		add(&lenient)
		bt := byType[r.Truth["root_cause"]]
		bt[0]++
		if r.Accepted {
			accepted++
			add(&strict)
			if ca && fa {
				bt[1]++
			}
			if r.Conclusion != nil && norm(culpritToBench(r.Conclusion.CulpritObject)) == norm(r.Truth["fault_object"]) {
				culpritCA++
			}
		}
		byType[r.Truth["root_cause"]] = bt
	}
	types := make([]string, 0, len(byType))
	for k := range byType {
		types = append(types, k)
	}
	sort.Strings(types)
	per := map[string]string{}
	for _, k := range types {
		per[k] = fmt.Sprintf("%d/%d", byType[k][1], byType[k][0])
	}
	return map[string]any{
		"cases_listed": len(rs), "cases_with_result": ran, "accepted_conclusions": accepted,
		"strict_platform_accepted":   map[string]int{"CA": strict.CA, "FA": strict.FA, "JRA": strict.JRA},
		"lenient_last_stated":        map[string]int{"CA": lenient.CA, "FA": lenient.FA, "JRA": lenient.JRA},
		"culprit_object_CA_accepted": culpritCA,
		"strict_JRA_by_truth_type":   per,
		"model_calls":                calls, "tokens_in": tin, "tokens_out": tout, "queries": queries, "sum_case_seconds": secs,
	}
}
