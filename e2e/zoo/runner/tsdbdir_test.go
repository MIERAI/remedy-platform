package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTSDBDirKeepFallback(t *testing.T) {
	d := t.TempDir()
	if err := os.MkdirAll(filepath.Join(d, "tsdb-keep", "k1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(d, "tsdb", "t1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := tsdbDir(d, "t1"); got != filepath.Join(d, "tsdb", "t1") {
		t.Errorf("t1: %s", got)
	}
	if got := tsdbDir(d, "k1"); got != filepath.Join(d, "tsdb-keep", "k1") {
		t.Errorf("k1 (pruned from tsdb, kept): %s", got)
	}
	if got := tsdbDir(d, "none"); got != filepath.Join(d, "tsdb", "none") {
		t.Errorf("none: %s", got)
	}
}
