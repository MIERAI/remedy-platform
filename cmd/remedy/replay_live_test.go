package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/server"
)

func TestReplayLiveArgs(t *testing.T) {
	var out bytes.Buffer
	if err := runReplay(context.Background(), &out, []string{"--live-model"}); err == nil {
		t.Error("--live-model without --trace or --corpus must fail")
	}
	if err := runReplay(context.Background(), &out, []string{"--live-model", "--trace", "a", "--corpus", "b"}); err == nil {
		t.Error("--trace and --corpus together must fail")
	}
}

// A scenario whose configuration cannot be loaded gives one error line per attempt; the run goes on and summarizes.
func TestReplayLiveCorpusConfigError(t *testing.T) {
	root := t.TempDir()
	v := filepath.Join(root, "broken")
	if err := os.MkdirAll(filepath.Join(v, "traces"), 0o755); err != nil {
		t.Fatal(err)
	}
	ev := `{"schema":"remedy-trace/v1","incident":"inc-1","attempt":1,"seq":0,"kind":"begin","begin":{"incident":{"ID":"inc-1"}}}` + "\n"
	if err := os.WriteFile(filepath.Join(v, "traces", "inc-1.jsonl"), []byte(ev), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(v, "remedy.yaml"), []byte("no_such_option: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	err := runReplayLive(context.Background(), &out, &errOut, liveOptions{on: true, corpus: root, concurrency: 2})
	if err != nil {
		t.Fatal(err)
	}
	var r server.LiveResult
	if err := json.Unmarshal(out.Bytes(), &r); err != nil {
		t.Fatalf("%v: %s", err, out.String())
	}
	if r.Scenario != "broken" || r.Incident != "inc-1" || r.Error == "" {
		t.Errorf("line: %+v", r)
	}
	if !strings.Contains(errOut.String(), "1 attempts: changed 0, same 0, errors 1") {
		t.Errorf("summary: %s", errOut.String())
	}
}
