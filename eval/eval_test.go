package eval

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/diagnose"
	"github.com/MIERAI/remedy-platform/internal/learn"
)

// fakeModel: concludes memory_leak with true claims for any incident; never a real model.
type fakeModel struct {
	mu    sync.Mutex
	spent float64
}

func (f *fakeModel) ID() string { return "fake" }
func (f *fakeModel) Spent() float64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.spent
}
func (f *fakeModel) Complete(_ context.Context, p string) (string, error) {
	f.mu.Lock()
	f.spent += 0.01
	f.mu.Unlock()
	if !strings.Contains(p, "you queried") {
		return `{"action":"query","queries":[{"source":"bundle","expr":"metric:jvm_heap_used:delta"}]}`, nil
	}
	return `{"action":"conclude","hypotheses":[{"statement":"leak","claims":[{"source":"bundle","expr":"metric:jvm_heap_used:delta","expect":"> 1e8"},{"source":"bundle","expr":"k8s:restart_count","expect":">= 1"}]}],
	"conclusion":{"hypothesis":0,"cause":"leak","category":"memory_leak","confidence":0.7},"fix":null}`, nil
}

func dataset(t *testing.T) string {
	dir := t.TempDir()
	for _, f := range []string{"INC-1998.json", "INC-1999.json"} {
		b, err := os.ReadFile(filepath.Join("..", "internal", "source", "bundle", "testdata", f))
		if err != nil {
			t.Fatal(err)
		}
		os.WriteFile(filepath.Join(dir, f), b, 0o644)
	}
	// a company bundle that must never be opened (unreadable: opening it would fail the run)
	os.WriteFile(filepath.Join(dir, "INC-0001.json"), []byte(`{}`), 0o000)
	return dir
}

func TestRunExportsLedgerAndReport(t *testing.T) {
	ledger := t.TempDir()
	res, err := Run(context.Background(), Config{Dataset: dataset(t), Model: &fakeModel{}, LedgerDir: ledger, Parallel: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Items) != 2 {
		t.Fatalf("items = %d", len(res.Items))
	}
	for _, it := range res.Items {
		if !it.Correct || it.Predicted != "memory_leak" || it.Error != "" {
			t.Errorf("%+v", it)
		}
	}
	if res.TotalCost < 0.039 || res.TotalCost > 0.041 {
		t.Errorf("cost %v", res.TotalCost)
	}
	outs, err := learn.ReadOutcomes(ledger)
	if err != nil || len(outs) != 2 || outs[0].Human != "correct" || outs[0].By != "ai" || outs[0].Category != "memory_leak" {
		t.Fatalf("outcomes %+v %v", outs, err)
	}
	// exported cases are valid case/v1 for the engine (no truth in labels)
	for _, id := range []string{"INC-1998", "INC-1999"} {
		c, err := diagnose.LoadCase(filepath.Join(ledger, "cases", "memory_leak", id+".json"))
		if err != nil {
			t.Fatal(err)
		}
		if len(c.Recorded) == 0 || c.Docs["overview"] == "" || !c.Expect.NoMatch {
			t.Errorf("case %s: %+v", id, c)
		}
		for k, v := range c.Symptom.Labels {
			if strings.Contains(v, "memory_leak") {
				t.Errorf("truth in label %s", k)
			}
		}
	}
	md := Markdown(res)
	for _, want := range []string{"成对指标", "覆盖率", "95% 下限", "代替人的确认", "按类别", "准确率门控", "只出报告"} {
		if !strings.Contains(md, want) {
			t.Errorf("report misses %q", want)
		}
	}
	cmp := Compare([]*Result{res, res}, []string{"a", "b"})
	if !strings.Contains(cmp, "结论一致 2/2") {
		t.Errorf("compare:\n%s", cmp)
	}
}

func TestBudgetStops(t *testing.T) {
	res, err := Run(context.Background(), Config{Dataset: dataset(t), Model: &fakeModel{}, Budget: 0.3, Parallel: 1})
	if err != nil {
		t.Fatal(err)
	}
	if res.Stopped == "" || len(res.Items) != 0 || len(res.NotRun) != 2 {
		t.Fatalf("stopped=%q items=%d notrun=%v", res.Stopped, len(res.Items), res.NotRun)
	}
}

func TestWilson(t *testing.T) {
	if l := wilsonLow(18, 20); l < 0.69 || l > 0.71 {
		t.Errorf("wilson(18/20) = %v, design §5 says ≈ 70%%", l)
	}
}
