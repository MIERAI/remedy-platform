package ai

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/port"
)

// The bundle prompt (eval) must not change when other sources get their own query language. Only the
// part before the vocabulary is compared: the vocabulary and the fix allowlist evolve on their own.
func TestBundlePromptUnchanged(t *testing.T) {
	want, err := os.ReadFile("testdata/prompt-bundle.golden")
	if err != nil {
		t.Fatal(err)
	}
	cut := func(s string) string { i := strings.Index(s, "CATEGORY VOCABULARY"); return s[:i] }
	for _, srcs := range []port.Sources{nil, SourceMap{"bundle": nil}} {
		got := systemPrompt(10, 16, []string{"bundle"}, srcs)
		if cut(got) != cut(string(want)) {
			t.Fatalf("bundle prompt changed:\n%s", cut(got))
		}
	}
}

type helpSource struct{}

func (helpSource) Name() string { return "prom" }
func (helpSource) Query(context.Context, port.Query) (port.Result, error) {
	return port.Result{}, nil
}
func (helpSource) QueryLanguage() string { return "QUERY LANGUAGE (source \"prom\"): PromQL here\n" }
func (helpSource) QueryExamples() (string, string, string, string) {
	return `up{job="a"}`, "vector(1)", `max(up)`, "== 1"
}

func TestPromptUsesSourceQueryLanguage(t *testing.T) {
	got := systemPrompt(10, 16, []string{"prom"}, SourceMap{"prom": helpSource{}})
	for _, want := range []string{
		`QUERY LANGUAGE (source "prom"): PromQL here`,
		`{"source":"prom","expr":"up{job=\"a\"}"}`,
		`{"source":"prom","expr":"max(up)","expect":"== 1"}`,
		"A hypothesis is accepted only if it has claims and ALL of them hold.",
		"Allowed sources: prom.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
	for _, bad := range []string{"metric:jvm_heap_used", "logs:grep", `"source":"bundle"`} {
		if strings.Contains(got, bad) {
			t.Errorf("prompt for a non-bundle source still mentions %q", bad)
		}
	}
	// a source without help gets a one-line note
	if got := systemPrompt(10, 16, []string{"other"}, SourceMap{}); !strings.Contains(got, `QUERY LANGUAGE (source "other"): no description`) {
		t.Error("no fallback note for a source without help")
	}
}

func TestExplainMissSeriesText(t *testing.T) {
	res := port.Result{Text: `kube_pod_container_status_last_terminated_reason{pod="p",reason="Completed"} = 1`}
	if h := explainMiss("== Completed", res); !strings.Contains(h, "contains completed") {
		t.Fatalf("hint %q", h)
	}
	if h := explainMiss("== Completed", port.Result{Text: "Completed later"}); h != "" {
		t.Fatalf("hint on a plain text: %q", h)
	}
}
