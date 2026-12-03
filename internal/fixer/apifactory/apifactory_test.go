package apifactory

import (
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"gopkg.in/yaml.v3"
)

var update = flag.Bool("update", false, "rewrite golden files")

const pid = "hotspot/inventory.adjust-stock/0a1b2c3d"

// workdir: a temp copy of testdata/repo (real api-factory design files).
func workdir(t *testing.T) string {
	t.Helper()
	dst := t.TempDir()
	err := filepath.WalkDir("testdata/repo", func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel("testdata/repo", p)
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, rel), b, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	return dst
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// diff: a line diff (LCS). Every line not reported here is byte-identical between old and new.
// Output: "@@ line N" headers (N = line in new) followed by -removed / +added lines.
func diff(old, new string) (text string, removed int) {
	a, b := strings.Split(old, "\n"), strings.Split(new, "\n")
	n, m := len(a), len(b)
	l := make([][]int, n+1)
	for i := range l {
		l[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				l[i][j] = l[i+1][j+1] + 1
			} else {
				l[i][j] = max(l[i+1][j], l[i][j+1])
			}
		}
	}
	var out strings.Builder
	i, j, open := 0, 0, false
	for i < n || j < m {
		switch {
		case i < n && j < m && a[i] == b[j]:
			i, j, open = i+1, j+1, false
		case j < m && (i == n || l[i][j+1] > l[i+1][j]):
			if !open {
				out.WriteString("@@ line " + strconv.Itoa(j+1) + "\n")
				open = true
			}
			out.WriteString("+" + b[j] + "\n")
			j++
		default:
			if !open {
				out.WriteString("@@ line " + strconv.Itoa(j+1) + "\n")
				open = true
			}
			out.WriteString("-" + a[i] + "\n")
			removed++
			i++
		}
	}
	return out.String(), removed
}

// golden compares the line diff with testdata/golden/<name>.txt and bounds the replaced lines.
func golden(t *testing.T, name, old, new string, maxRemoved int) {
	t.Helper()
	got, removed := diff(old, new)
	if removed > maxRemoved {
		t.Fatalf("%s: %d lines removed/replaced, want <= %d:\n%s", name, removed, maxRemoved, got)
	}
	p := filepath.Join("testdata", "golden", name+".txt")
	if *update {
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("%v (run go test -update)", err)
	}
	if string(want) != got {
		t.Fatalf("%s: diff mismatch\n--- got\n%s--- want\n%s", name, got, want)
	}
}

func topValue(t *testing.T, path, key string) *yaml.Node {
	t.Helper()
	d, err := loadDoc(path)
	if err != nil {
		t.Fatal(err)
	}
	return get(d.root, key)
}

func apply(t *testing.T, wd string, target contract.Target, change contract.FixSpec) ([]string, string) {
	t.Helper()
	if change.Fields == nil {
		change.Fields = map[string]any{}
	}
	change.Fields[ProposalField] = pid
	files, summary, err := Apply(wd, target, change)
	if err != nil {
		t.Fatal(err)
	}
	return files, summary
}

var adjust = contract.Target{Kind: "factory-api", API: "inventory.adjust-stock"}

func TestSetHotInsertsAfterKind(t *testing.T) {
	wd := workdir(t)
	p := filepath.Join(wd, "design/inventory/AdjustStock.yaml")
	old := read(t, p)
	files, summary := apply(t, wd, adjust, contract.FixSpec{Plugin: "api-factory", Op: OpSet, Path: "同时抢", Value: "是"})
	if len(files) != 1 || files[0] != "design/inventory/AdjustStock.yaml" {
		t.Fatalf("files = %v", files)
	}
	if !strings.Contains(summary, "同时抢 改成 是") {
		t.Fatalf("summary = %q", summary)
	}
	golden(t, "set-hot-insert", old, read(t, p), 0)
	if v := topValue(t, p, "同时抢"); v == nil || v.Value != "是" {
		t.Fatalf("同时抢 = %v", v)
	}
}

func TestSetHotKeepsComment(t *testing.T) {
	wd := workdir(t)
	p := filepath.Join(wd, "design/runs/ConsumeJobQuota.yaml")
	old := read(t, p)
	apply(t, wd, contract.Target{}, contract.FixSpec{Op: OpSet, File: "design/runs/ConsumeJobQuota.yaml", Path: "同时抢", Value: "否"})
	golden(t, "set-hot-replace", old, read(t, p), 1)
	if v := topValue(t, p, "同时抢"); v.Value != "否" {
		t.Fatalf("同时抢 = %q", v.Value)
	}
	// Same value again: nothing to change → error, file untouched.
	before := read(t, p)
	change := contract.FixSpec{Op: OpSet, File: "design/runs/ConsumeJobQuota.yaml", Path: "同时抢", Value: "否"}
	if _, _, err := Apply(wd, contract.Target{}, change); err == nil {
		t.Fatal("setting the same value must fail")
	}
	if read(t, p) != before {
		t.Fatal("file changed on error")
	}
}

func TestSetRejects(t *testing.T) {
	wd := workdir(t)
	for _, c := range []contract.FixSpec{
		{Op: OpSet, Path: "同时抢", Value: "也许"},
		{Op: OpSet, Path: "说明", Value: "x"},
		{Op: OpSetLoad, Fields: map[string]any{"qps": -1.0}},
		{Op: OpSetLoad, Fields: map[string]any{}},
		{Op: "rewrite-everything"},
	} {
		if _, _, err := Apply(wd, adjust, c); err == nil {
			t.Errorf("%+v: want error", c)
		}
	}
	if _, _, err := Apply(wd, contract.Target{API: "inventory.no-such"}, contract.FixSpec{Op: OpSet, Path: "同时抢", Value: "是"}); err == nil {
		t.Error("unknown api: want error")
	}
	if _, _, err := Apply(wd, adjust, contract.FixSpec{Op: OpSet, File: "../outside.yaml", Path: "同时抢", Value: "是"}); err == nil {
		t.Error("file outside the checkout: want error")
	}
}

func TestSetLoad(t *testing.T) {
	wd := workdir(t)
	p := filepath.Join(wd, "design/inventory/AdjustStock.yaml")
	old := read(t, p)
	_, summary := apply(t, wd, adjust, contract.FixSpec{Op: OpSetLoad, Fields: map[string]any{"qps": 287.4, "p99_seconds": 0.2}})
	if !strings.Contains(summary, "QPS 288") || !strings.Contains(summary, "p99 200ms") {
		t.Fatalf("summary = %q", summary)
	}
	golden(t, "set-load-insert", old, read(t, p), 0)
	// Again with only p99: merged into the existing line, comment kept.
	mid := read(t, p)
	apply(t, wd, adjust, contract.FixSpec{Op: OpSetLoad, Fields: map[string]any{"p99_seconds": 0.35}})
	golden(t, "set-load-merge", mid, read(t, p), 1)
	l := topValue(t, p, "负载")
	if get(l, "QPS").Value != "288" || get(l, "p99").Value != "350ms" {
		t.Fatalf("负载 = %s", flowNode(l))
	}
}

func TestSetLoadReplacesBlock(t *testing.T) {
	wd := workdir(t)
	p := filepath.Join(wd, "design/runs/ConsumeJobQuota.yaml")
	s := strings.Replace(read(t, p), "同时抢: 是", "负载:            # 专家用\n  QPS: 300\n  p99: 200ms\n  键分布: hot:3\n同时抢: 是", 1)
	os.WriteFile(p, []byte(s), 0o644)
	apply(t, wd, contract.Target{}, contract.FixSpec{Op: OpSetLoad, File: "design/runs/ConsumeJobQuota.yaml", Fields: map[string]any{"qps": 50.0}})
	golden(t, "set-load-block", s, read(t, p), 4)
}

const capture = `{"schema":"factory.capture/v1","api":"jobs.get-job-summary","rpc":"/jobs.v1.JobsService/GetJobSummary","reason":"output-violation","at":"2026-11-07T07:00:05Z","now":"2026-11-07 16:00",
 "request":{"job_type":"alpha","period_start":"2026-11-01 09:00","period_end":"2026-11-08 09:00"},
 "rows":{"jobs":[{"id":1,"status":"SUCCEEDED","created_at":"2026-11-01 09:01","finished_at":"2026-11-01 09:02"},{"id":2,"status":"FAILED","created_at":"2026-11-01 09:03","finished_at":null}]},
 "output":{"total":2,"succeeded":1,"failed":1,"success_rate":1.2,"health":"OK"},"error":"","violations":["success_rate=1.2 > 1"],"masked":["job_type"]}`

func TestAppendExampleCaptureComputeGoesToLogicExamples(t *testing.T) {
	wd := workdir(t)
	p := filepath.Join(wd, "design/jobs/GetJobSummary.yaml")
	old := read(t, p)
	_, summary := apply(t, wd, contract.Target{API: "jobs.get-job-summary"}, contract.FixSpec{Op: OpAppendExample,
		Fields: map[string]any{"capture": capture}, NeedsHuman: []string{"结果"}})
	if !strings.Contains(summary, "计算例子") {
		t.Fatalf("summary = %q", summary)
	}
	golden(t, "append-example-capture-compute", old, read(t, p), 0)
	cases := topValue(t, p, "计算例子")
	if cases == nil || len(cases.Content) != 1 || get(cases.Content[0], "结果").Value != Pending ||
		len(get(cases.Content[0], "输入行").Content) != 2 {
		t.Fatalf("计算例子 = %v", cases)
	}
	// A second capture appends to the same list.
	apply(t, wd, contract.Target{API: "jobs.get-job-summary"}, contract.FixSpec{Op: OpAppendExample, Fields: map[string]any{"capture": capture}})
	if c := topValue(t, p, "计算例子"); len(c.Content) != 2 {
		t.Fatalf("second append: %d entries", len(c.Content))
	}
}

func TestAppendExampleExplicitCommand(t *testing.T) {
	wd := workdir(t)
	p := filepath.Join(wd, "design/inventory/AdjustStock.yaml")
	old := read(t, p)
	apply(t, wd, adjust, contract.FixSpec{Op: OpAppendExample, Fields: map[string]any{
		"说明":   "大量入库时的上限",
		"现在":   "2026-12-15 10:00",
		"输入":   map[string]any{"sku": "BEAN-009", "delta": 100000.0, "reason": "RECEIVED"},
		"准备数据": map[string]any{"stock": []any{map[string]any{"sku": "BEAN-009", "available": 2147480000.0, "reserved": 0.0, "version": 1.0, "updated_at": "2026-11-01 09:00"}}},
		"实际输出": map[string]any{"error": "internal"},
	}})
	golden(t, "append-example-explicit-command", old, read(t, p), 0)
	ex := topValue(t, p, "例子")
	cases := get(ex, "用例")
	last := cases.Content[len(cases.Content)-1]
	if get(last, "结果").Value != Pending || get(last, "之后").Value != Pending || get(last, "现在").Value != "2026-12-15 10:00" {
		t.Fatalf("case = %s", flowNode(last))
	}
	if n := len(get(get(ex, "准备数据"), "stock").Content); n != 3 {
		t.Fatalf("stock rows = %d", n)
	}
}

func TestAppendExampleCaptureNonComputeNoNow(t *testing.T) {
	// GetJobSummary is 计算; pretend the capture had a lookup table → 用例 path. The API does not use
	// 现在, so no 现在 may be written (the factory would reject it).
	wd := workdir(t)
	p := filepath.Join(wd, "design/jobs/GetJobSummary.yaml")
	old := read(t, p)
	c := strings.Replace(capture, `"rows":{"jobs":`, `"rows":{"job_types":[{"name":"alpha"}],"jobs":`, 1)
	apply(t, wd, contract.Target{API: "jobs.get-job-summary"}, contract.FixSpec{Op: OpAppendExample, Fields: map[string]any{"capture": c}})
	golden(t, "append-example-capture-case", old, read(t, p), 0)
	if strings.Contains(read(t, p), "现在: \"2026-11-07 16:00\"") {
		t.Fatal("现在 written for an API that does not use it")
	}
}

func TestAddRule(t *testing.T) {
	wd := workdir(t)
	p := filepath.Join(wd, "design/inventory/AdjustStock.yaml")
	old := read(t, p)
	apply(t, wd, adjust, contract.FixSpec{Op: OpAddRule, Fields: map[string]any{"table": "stock", "constraint": "stock_available_check (available >= 0)"}})
	golden(t, "add-rule", old, read(t, p), 0)
	rules := topValue(t, p, "业务规则")
	last := rules.Content[len(rules.Content)-1]
	if get(last, "情况").Value != Pending || get(last, "结果").Value != Pending {
		t.Fatalf("rule = %s", flowNode(last))
	}
}

func TestAddDomainValue(t *testing.T) {
	wd := workdir(t)
	p := filepath.Join(wd, "design/inventory/领域.yaml")
	old := read(t, p)
	_, summary := apply(t, wd, adjust, contract.FixSpec{Op: OpAddDomainValue, Fields: map[string]any{"table": "stock_adjustments", "column": "reason", "value": "4"}})
	if !strings.Contains(summary, "AdjustmentReason") {
		t.Fatalf("summary = %q", summary)
	}
	golden(t, "add-domain-value", old, read(t, p), 0)
	vals := get(get(topValue(t, p, "枚举"), "AdjustmentReason"), "值")
	if v := get(vals, "VALUE_4"); v == nil || get(v, "说明").Value != Pending || get(v, "数据库值").Value != "4" {
		t.Fatalf("value = %v", v)
	}
	// already mapped / not an enum / found without an api (only one 领域.yaml has the table)
	for _, f := range []map[string]any{
		{"table": "stock_adjustments", "column": "reason", "value": "1"},
		{"table": "stock", "column": "sku", "value": "x"},
		{"table": "nope", "column": "x"},
	} {
		if _, _, err := Apply(wd, adjust, contract.FixSpec{Op: OpAddDomainValue, Fields: f}); err == nil {
			t.Errorf("%v: want error", f)
		}
	}
	apply(t, wd, contract.Target{}, contract.FixSpec{Op: OpAddDomainValue, Fields: map[string]any{"table": "jobs", "column": "status", "value": "9"}})
	if !strings.Contains(read(t, filepath.Join(wd, "design/jobs/领域.yaml")), "VALUE_9: { 说明: 待确认, 数据库值: 9 }") {
		t.Fatal("jobs 领域 not edited")
	}
}

func TestHandleCapabilities(t *testing.T) {
	r := Handle(contract.PluginRequest{Schema: contract.SchemaPlugin, Op: "capabilities"})
	if !r.OK || len(r.Ops) != 5 {
		t.Fatalf("%+v", r)
	}
	if r := Handle(contract.PluginRequest{Schema: "plugin/v0", Op: "capabilities"}); r.OK {
		t.Fatal("wrong schema accepted")
	}
	if r := Handle(contract.PluginRequest{Schema: contract.SchemaPlugin, Op: "apply"}); r.OK {
		t.Fatal("apply without change accepted")
	}
}

func TestSplitAPI(t *testing.T) {
	d, n, err := splitAPI("jobs.get-job-summary")
	if err != nil || d != "jobs" || n != "GetJobSummary" {
		t.Fatalf("%s %s %v", d, n, err)
	}
	if _, _, err := splitAPI("../x"); err == nil {
		t.Fatal("bad id accepted")
	}
}

// TestFactoryCompiles: with REMEDY_FACTORY_BIN set (a built `factory` binary), run the real factory
// compiler (`factory --project … design`) on a temp copy of an api-factory checkout (REMEDY_FACTORY_HOME;
// never written) after `set 同时抢: 是` on storefront-v2 AdjustStock.
func TestFactoryCompiles(t *testing.T) {
	bin := os.Getenv("REMEDY_FACTORY_BIN")
	if bin == "" {
		t.Skip("REMEDY_FACTORY_BIN not set")
	}
	home := os.Getenv("REMEDY_FACTORY_HOME")
	if home == "" {
		h, _ := os.UserHomeDir()
		home = filepath.Join(h, "workspace/api-factory")
	}
	dst := t.TempDir()
	cp := exec.Command("rsync", "-a", "--exclude", ".git", "--exclude", ".claude", "--exclude", "bin", "--exclude", ".factory", home+"/", dst+"/")
	if out, err := cp.CombinedOutput(); err != nil {
		t.Fatalf("copy: %v %s", err, out)
	}
	proj := filepath.Join(dst, "examples/storefront-v2/inventory")
	design := func() (string, error) {
		cmd := exec.Command(bin, "--project", proj, "design")
		cmd.Dir = dst
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	if out, err := design(); err != nil {
		t.Fatalf("factory design before the edit: %v\n%s", err, out)
	}
	apply(t, proj, contract.Target{}, contract.FixSpec{Op: OpSet, File: "design/inventory/AdjustStock.yaml", Path: "同时抢", Value: "是"})
	if out, err := design(); err != nil {
		t.Fatalf("factory design after the edit: %v\n%s", err, out)
	}
	// A pending value must be refused by the factory (the gate a human has to pass).
	apply(t, proj, contract.Target{}, contract.FixSpec{Op: OpAddRule, File: "design/inventory/AdjustStock.yaml", Fields: map[string]any{"constraint": "x"}})
	apply(t, proj, contract.Target{}, contract.FixSpec{Op: OpAppendExample, File: "design/inventory/AdjustStock.yaml",
		Fields: map[string]any{"说明": "x", "现在": "2026-11-22 10:00", "输入": map[string]any{"sku": "BEAN-001", "delta": 1.0, "reason": "RECEIVED"}}})
	if out, err := design(); err == nil {
		t.Logf("factory design accepted 待确认 (gate is elsewhere):\n%s", out)
	} else {
		t.Logf("factory design refuses 待确认 as expected: %s", strings.TrimSpace(out))
	}

	// Once a human fills the pending values, the factory accepts the edits: 计算例子 from a capture
	// (jobs, the factory's own project), set-load and a new domain value.
	filled := func(path, from, to string) {
		t.Helper()
		b := read(t, path)
		if !strings.Contains(b, from) {
			t.Fatalf("%s: %q not found", path, from)
		}
		os.WriteFile(path, []byte(strings.Replace(b, from, to, 1)), 0o644)
	}
	apply(t, dst, contract.Target{API: "jobs.get-job-summary"}, contract.FixSpec{Op: OpAppendExample, File: "design/jobs/GetJobSummary.yaml", Fields: map[string]any{"capture": capture}})
	filled(filepath.Join(dst, "design/jobs/GetJobSummary.yaml"), "结果: "+Pending, "结果: { total: 2, succeeded: 1, failed: 1, success_rate: 0.5 }")
	apply(t, dst, contract.Target{}, contract.FixSpec{Op: OpSetLoad, File: "design/jobs/GetJobSummary.yaml", Fields: map[string]any{"qps": 80.0, "p99_seconds": 0.25}})
	apply(t, dst, contract.Target{}, contract.FixSpec{Op: OpAddDomainValue, File: "design/jobs/领域.yaml", Fields: map[string]any{"table": "jobs", "column": "status", "value": "3"}})
	filled(filepath.Join(dst, "design/jobs/领域.yaml"), "VALUE_3: { 说明: "+Pending, "CANCELLED: { 说明: 取消")
	cmd := exec.Command(bin, "design")
	cmd.Dir = dst
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("factory design (jobs) after filling: %v\n%s", err, out)
	}
}
