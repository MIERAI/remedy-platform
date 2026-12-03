package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/fixer"
)

func TestRun(t *testing.T) {
	var out bytes.Buffer
	if code := run(strings.NewReader(`{"schema":"plugin/v1","op":"capabilities"}`), &out); code != 0 {
		t.Fatalf("exit %d: %s", code, out.String())
	}
	var resp contract.PluginResponse
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil || !resp.OK || len(resp.Ops) == 0 {
		t.Fatalf("%+v %v", resp, err)
	}
	out.Reset()
	if code := run(strings.NewReader(`not json`), &out); code == 0 {
		t.Fatal("invalid request must exit non-zero")
	}
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil || resp.OK || resp.Schema != contract.SchemaPlugin {
		t.Fatalf("%+v %v", resp, err)
	}
}

// TestThroughFixerClient: the built plugin, driven by internal/fixer over plugin/v1, on a git checkout.
func TestThroughFixerClient(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the plugin")
	}
	bin := t.TempDir()
	build := exec.Command("go", "build", "-o", filepath.Join(bin, "remedy-fixer-api-factory"), ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	wd := t.TempDir()
	if out, err := exec.Command("cp", "-R", "../../internal/fixer/apifactory/testdata/repo/.", wd).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}, {"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "commit", "-qm", "init"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = wd
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
	c := fixer.New(bin)
	resp, err := c.Apply(context.Background(), "api-factory", wd, contract.Target{API: "inventory.adjust-stock"},
		contract.FixSpec{Plugin: "api-factory", Op: "set", Path: "同时抢", Value: "是", Fields: map[string]any{"remedy_proposal": "p/1"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.FilesChanged) != 1 || resp.FilesChanged[0] != "design/inventory/AdjustStock.yaml" {
		t.Fatalf("%+v", resp)
	}
	if _, err := c.Apply(context.Background(), "api-factory", wd, contract.Target{API: "inventory.adjust-stock"},
		contract.FixSpec{Plugin: "api-factory", Op: "delete-everything"}); err == nil {
		t.Fatal("unsupported op accepted")
	}
}
