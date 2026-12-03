package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

func TestCaptureScanAndQuery(t *testing.T) {
	dir := "../../internal/source/capture/testdata"
	var out, sum bytes.Buffer
	if err := runCapture(context.Background(), &out, &sum, []string{"scan", "--dir", dir, "--repo", "/r"}); err != nil {
		t.Fatal(err)
	}
	var s contract.Symptom
	if err := json.Unmarshal(out.Bytes(), &s); err != nil || s.Kind != "output-violation" || s.Target.Repo != "/r" || s.Annotations["capture"] == "" {
		t.Fatalf("%v %+v", err, s)
	}
	if !strings.Contains(sum.String(), "1 个症状") {
		t.Errorf("summary: %s", sum.String())
	}
	out.Reset()
	if err := runCapture(context.Background(), &out, &sum, []string{"query", "--dir", dir, "--at", "2026-12-01T00:00:00Z", "capture:count:jobs.get-job-summary:7d"}); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out.String()) != `{"text":"","value":2}` {
		t.Errorf("query: %s", out.String())
	}
	if err := runCapture(context.Background(), &out, &sum, []string{"propose", "--dir", dir}); err == nil {
		t.Error("propose without --repo accepted")
	}
}
