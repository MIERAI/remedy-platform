package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func writeBlockMeta(t *testing.T, dir, ulid string, minMs int64) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, ulid), 0o755); err != nil {
		t.Fatal(err)
	}
	b := `{"ulid":"` + ulid + `","minTime":` + strconv.FormatInt(minMs, 10) + `,"maxTime":` + strconv.FormatInt(minMs+7200000, 10) + `}`
	if err := os.WriteFile(filepath.Join(dir, ulid, "meta.json"), []byte(b), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestTSDBCovers(t *testing.T) {
	start := time.Date(2026, 12, 9, 16, 25, 0, 0, time.UTC) // the copy's oldest sample
	before, after := start.Add(-time.Minute), start.Add(time.Hour)
	cases := []struct {
		name        string
		block, head bool
		at          time.Time
		want        bool
	}{
		{"blocks only, covers", true, false, after, true},
		{"blocks only, before the block", true, false, before, false},
		{"head only, covers", false, true, after, true},
		{"head only, at the oldest sample", false, true, start, true},
		{"head only, before the head", false, true, before, false},
		{"neither", false, false, after, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			if c.block {
				writeBlockMeta(t, dir, "01KBLOCK", start.UnixMilli())
			}
			if c.head {
				if err := writeCopyMeta(dir, start.UnixMilli()); err != nil {
					t.Fatal(err)
				}
			}
			if got := tsdbCovers(dir, c.at); got != c.want {
				t.Fatalf("tsdbCovers(%s) = %v, want %v", c.at, got, c.want)
			}
		})
	}
}

func TestParseHeadMinTime(t *testing.T) {
	ok := `{"status":"success","data":{"headStats":{"numSeries":10,"chunkCount":20,"minTime":1765297500000,"maxTime":1765304000000}}}`
	if got, err := parseHeadMinTime(strings.NewReader(ok)); err != nil || got != 1765297500000 {
		t.Fatalf("got %d, %v", got, err)
	}
	for name, body := range map[string]string{
		"empty head": `{"status":"success","data":{"headStats":{"minTime":9223372036854775807,"maxTime":-9223372036854775808}}}`,
		"no stats":   `{"status":"success","data":{}}`,
		"error":      `{"status":"error","error":"boom"}`,
		"not json":   `<html>`,
	} {
		if _, err := parseHeadMinTime(strings.NewReader(body)); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}
