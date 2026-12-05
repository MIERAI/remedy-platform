package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNormalizeInput(t *testing.T) {
	a := "<<<DATA 0123456789abcdef doc:k8s>>>\nx /w/replay/run-123456/gitops y\n<<<END DATA 0123456789abcdef doc:k8s>>>\n"
	b := "<<<DATA fedcba9876543210 doc:k8s>>>\nx /w/replay/run-987/gitops y\n<<<END DATA fedcba9876543210 doc:k8s>>>\n"
	na := normalizeInput(a, map[string]string{"/w/replay/run-123456": "$RUN"})
	nb := normalizeInput(b, map[string]string{"/w/replay/run-987": "$RUN"})
	if na != nb {
		t.Fatalf("not equal:\n%s\n%s", na, nb)
	}
	if !strings.Contains(na, "<<<DATA NONCE doc:k8s>>>") || !strings.Contains(na, "$RUN/gitops") {
		t.Fatalf("normalized: %s", na)
	}
	// a real difference stays
	if normalizeInput("value=1", nil) == normalizeInput("value=2", nil) {
		t.Fatal("content difference lost")
	}
}

func TestModelStubAndCassette(t *testing.T) {
	dir := t.TempDir()
	res := filepath.Join(dir, "res", "logs", "fx")
	_ = os.MkdirAll(res, 0o755)
	write := func(name string, replies ...string) {
		var tr []map[string]string
		for _, r := range replies {
			tr = append(tr, map[string]string{"reply": r})
		}
		b, _ := json.Marshal(map[string]any{"transcript": tr})
		_ = os.WriteFile(filepath.Join(res, name), b, 0o644)
	}
	// trajectory 2 starts later than trajectory 1; trajectory 1 has two diagnoses (passes)
	write("inc-a-run-111-sym-x-20261205T050000.000.json", "r1-pass2")
	write("inc-a-run-111-sym-x-20261205T040000.000.json", "r1-a", "r1-b")
	write("inc-a-run-222-sym-x-20261205T045000.000.json", "r2-a")
	replies, use, err := cassetteFor(filepath.Join(dir, "res"), "fx", "inc-a", 1)
	if err != nil || strings.Join(replies, ",") != "r1-a,r1-b,r1-pass2" || use.Source != "run-111" || use.Replies != 3 {
		t.Fatalf("repeat 1: %v %+v %v", replies, use, err)
	}
	replies, _, _ = cassetteFor(filepath.Join(dir, "res"), "fx", "inc-a", 2)
	if strings.Join(replies, ",") != "r2-a" {
		t.Fatalf("repeat 2: %v", replies)
	}
	if _, use, _ := cassetteFor(filepath.Join(dir, "res"), "fx", "inc-a", 3); !use.Missing {
		t.Fatal("repeat 3 should be missing")
	}

	cas := filepath.Join(dir, "cassette.json")
	b, _ := json.Marshal([]string{"first"})
	_ = os.WriteFile(cas, b, 0o644)
	stub := filepath.Join(dir, "stub")
	for i, want := range []string{"first", `{"action":"give_up","reason":"inputs-only replay: no model"}`} {
		var out strings.Builder
		if err := modelStubMain([]string{"--dir", stub, "--cassette", cas, "--model", "m", "--system", "SYS"}, strings.NewReader("prompt"), &out); err != nil {
			t.Fatal(err)
		}
		if out.String() != want {
			t.Fatalf("call %d: %q", i+1, out.String())
		}
	}
	use = &CassetteUse{Replies: 1}
	if err := recordInputs(stub, filepath.Join(dir, "out"), "fx", "inc-a", 1, nil, use); err != nil {
		t.Fatal(err)
	}
	var rec InputRecord
	rb, _ := os.ReadFile(filepath.Join(dir, "out", "inputs", "fx", "inc-a", "r1.json"))
	if err := json.Unmarshal(rb, &rec); err != nil || len(rec.Calls) != 2 || rec.Calls[0].Reply != "cassette" || !rec.Cassette.Exhausted || rec.Cassette.Used != 1 {
		t.Fatalf("record: %+v %v", rec, err)
	}
}

func TestModelTee(t *testing.T) {
	dir := t.TempDir()
	tee := filepath.Join(dir, "tee")
	// the "model": echoes a fixed answer, ignores the appended --model / --system
	var out, errb strings.Builder
	code, err := modelTeeMain([]string{"--dir", tee, "--", "sh", "-c", `cat >/dev/null; printf '{"action":"give_up"}'`, "x", "--model", "m", "--system", "SYS"},
		strings.NewReader("the prompt"), &out, &errb)
	if err != nil || code != 0 || out.String() != `{"action":"give_up"}` {
		t.Fatalf("code=%d err=%v out=%q stderr=%q", code, err, out.String(), errb.String())
	}
	if err := keepCalls(tee, filepath.Join(dir, "res"), "fx", "inc-a", 2); err != nil {
		t.Fatal(err)
	}
	replies, ok := recordedCalls(filepath.Join(dir, "res"), "fx", "inc-a", 2)
	if !ok || len(replies) != 1 || replies[0] != `{"action":"give_up"}` {
		t.Fatalf("recorded: %v %v", replies, ok)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "res", "calls", "fx", "inc-a", "r2-call-001.json"))
	var c stubCall
	if json.Unmarshal(b, &c) != nil || c.System != "SYS" || c.Prompt != "the prompt" {
		t.Fatalf("call: %s", b)
	}
	// a failing model: exit code passed through, nothing recorded
	code, _ = modelTeeMain([]string{"--dir", filepath.Join(dir, "tee2"), "--", "sh", "-c", "exit 3"}, strings.NewReader(""), &out, &errb)
	if code != 3 {
		t.Fatalf("exit code %d", code)
	}
	if fs, _ := filepath.Glob(filepath.Join(dir, "tee2", "*")); len(fs) != 0 {
		t.Fatalf("failed call recorded: %v", fs)
	}
}
