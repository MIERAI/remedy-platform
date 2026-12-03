package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

func TestRuleTestAndLintCommands(t *testing.T) {
	var out bytes.Buffer
	if err := ruleTest([]string{"--rules", "../../rules", "--cases", "../../testdata/cases"}, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "0 失败") {
		t.Fatal(out.String())
	}
	out.Reset()
	if err := ruleLint([]string{"--rules", "../../rules"}, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
}

func TestDiagnoseCommand(t *testing.T) {
	var out, sum bytes.Buffer
	err := diagnoseCmd([]string{"--rules", "../../rules", "--case", "../../testdata/cases/hotspot-row-lock-flash-sale.json"}, &out, &sum)
	if err != nil {
		t.Fatal(err)
	}
	var d contract.Diagnosis
	if err := json.Unmarshal(out.Bytes(), &d); err != nil || d.Rule != "hotspot-row-lock" {
		t.Fatalf("json: %v %+v", err, d)
	}
	if !strings.Contains(sum.String(), "修在 L2") || !strings.Contains(sum.String(), "同时抢 = 是") {
		t.Fatal(sum.String())
	}
}
