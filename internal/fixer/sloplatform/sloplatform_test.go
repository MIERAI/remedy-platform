package sloplatform

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

func workdir(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("testdata/storefront/app.yaml")
	if err != nil {
		t.Fatal(err)
	}
	d := t.TempDir()
	if err := os.MkdirAll(filepath.Join(d, "storefront"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "storefront", "app.yaml"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	return d
}

func read(t *testing.T, d string) string {
	b, err := os.ReadFile(filepath.Join(d, "storefront", "app.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// lineDiff: lines only in a, lines only in b (multiset, order ignored).
func lineDiff(a, b string) (onlyA, onlyB []string) {
	cnt := map[string]int{}
	for _, l := range strings.Split(a, "\n") {
		cnt[l]++
	}
	for _, l := range strings.Split(b, "\n") {
		cnt[l]--
	}
	for l, n := range cnt {
		for ; n > 0; n-- {
			onlyA = append(onlyA, l)
		}
		for ; n < 0; n++ {
			onlyB = append(onlyB, l)
		}
	}
	return
}

// The real case (gitops-manifests #194, done by hand on 2026-12-01): api left the request path, its two
// SLOs are retired, and capacity.slos loses them too. Everything else stays byte-identical.
func TestRetireLikeTheHandMadeChange(t *testing.T) {
	d := workdir(t)
	before := read(t, d)
	files, sum, err := Apply(d, contract.FixSpec{Plugin: "slo-platform", Op: OpRetireSLO, File: "storefront/app.yaml",
		Fields: map[string]any{"slos": []any{"api-availability", "api-latency"}, ProposalField: "observability_gap/x"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || !strings.Contains(sum, "api-availability") {
		t.Fatalf("%v %q", files, sum)
	}
	after := read(t, d)
	gone, added := lineDiff(before, after)
	if len(gone) != 10 || len(added) != 1 {
		t.Fatalf("gone %d %q\nadded %q", len(gone), gone, added)
	}
	if added[0] != "  slos: [web-availability, web-latency, order-intake]" {
		t.Fatalf("capacity line %q", added[0])
	}
	for _, l := range gone {
		if !strings.Contains(l, "api") && !strings.Contains(l, "GET /products") && !strings.Contains(l, "objective: 99") {
			t.Fatalf("removed an unrelated line %q", l)
		}
	}
	// the comment that introduces the next item (order pipeline) is kept
	if !strings.Contains(after, "  # The order pipeline") || !strings.Contains(after, "  - name: order-intake") {
		t.Fatal("next item or its comment lost")
	}
	// again: nothing to do
	if _, _, err := Apply(d, contract.FixSpec{Op: OpRetireSLO, File: "storefront/app.yaml", Fields: map[string]any{"slos": []string{"api-latency"}}}); err == nil {
		t.Fatal("second retire should be refused")
	}
}

func TestSetEnvironments(t *testing.T) {
	d := workdir(t)
	_, _, err := Apply(d, contract.FixSpec{Op: OpSetEnvironments, File: "storefront/app.yaml",
		Fields: map[string]any{"slos": []string{"api-availability", "api-latency"}, "environments": []string{"prod"}, ProposalField: "p1"}})
	if err != nil {
		t.Fatal(err)
	}
	after := read(t, d)
	if strings.Count(after, "    environments: [prod]   # remedy: p1") != 2 {
		t.Fatalf("%s", after)
	}
	// existing list is replaced in place
	_, _, err = Apply(d, contract.FixSpec{Op: OpSetEnvironments, File: "storefront/app.yaml",
		Fields: map[string]any{"slos": []string{"api-latency"}, "environments": []string{"staging", "prod"}}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(read(t, d), "environments: [staging, prod]") {
		t.Fatal("not replaced")
	}
}

func TestSetMatcher(t *testing.T) {
	d := workdir(t)
	_, _, err := Apply(d, contract.FixSpec{Op: OpSetMatcher, File: "storefront/app.yaml",
		Fields: map[string]any{"slo": "api-latency", "label": "route", "from": "GET /products", "to": "GET /products/{id}"}})
	if err != nil {
		t.Fatal(err)
	}
	after := read(t, d)
	if !strings.Contains(after, `matchers: 'app="api", route="GET /products/{id}"'`) || !strings.Contains(after, `app="api", route="GET /products"', errors`) {
		t.Fatalf("%s", after)
	}
}

func TestRefusals(t *testing.T) {
	d := workdir(t)
	for name, c := range map[string]contract.FixSpec{
		"unknown slo":   {Op: OpRetireSLO, File: "storefront/app.yaml", Fields: map[string]any{"slos": []string{"nope"}}},
		"path escape":   {Op: OpRetireSLO, File: "../storefront/app.yaml", Fields: map[string]any{"slos": []string{"api-latency"}}},
		"not app.yaml":  {Op: OpRetireSLO, File: "storefront/x.yaml", Fields: map[string]any{"slos": []string{"api-latency"}}},
		"quote in to":   {Op: OpSetMatcher, File: "storefront/app.yaml", Fields: map[string]any{"slo": "api-latency", "label": "route", "from": "GET /products", "to": `x"y`}},
		"matcher not 1": {Op: OpSetMatcher, File: "storefront/app.yaml", Fields: map[string]any{"slo": "api-latency", "label": "route", "from": "GET /nope", "to": "x"}},
		"capacity only": {Op: OpRetireSLO, File: "storefront/app.yaml", Fields: map[string]any{"slos": []string{"web-availability", "web-latency", "api-availability", "api-latency", "order-intake"}}},
		"bad env":       {Op: OpSetEnvironments, File: "storefront/app.yaml", Fields: map[string]any{"slos": []string{"api-latency"}, "environments": []string{"Prod!"}}},
	} {
		if _, _, err := Apply(d, c); err == nil {
			t.Errorf("%s: not refused", name)
		}
	}
	before, _ := os.ReadFile("testdata/storefront/app.yaml")
	if read(t, d) != string(before) {
		t.Fatal("a refused change wrote the file")
	}
}

func TestHandleCapabilities(t *testing.T) {
	r := Handle(contract.PluginRequest{Schema: contract.SchemaPlugin, Op: "capabilities"})
	if !r.OK || len(r.Ops) != 3 {
		t.Fatalf("%+v", r)
	}
}
