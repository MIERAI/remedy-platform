package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

func writeBlock(t *testing.T, dir, name string, from, to time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, name, "chunks"), 0o755); err != nil {
		t.Fatal(err)
	}
	meta := fmt.Sprintf(`{"minTime":%d,"maxTime":%d}`, from.UnixMilli(), to.UnixMilli())
	if err := os.WriteFile(filepath.Join(dir, name, "meta.json"), []byte(meta), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestPackWindowAndParts(t *testing.T) {
	t0 := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	fs := []Fixture{
		{Incidents: []FixtureIncident{{Symptom: contract.Symptom{StartsAt: t0.Add(10 * time.Hour)}, EvalAt: t0.Add(10*time.Hour + 3*time.Minute)}}},
		{Incidents: []FixtureIncident{{EvalAt: t0.Add(11 * time.Hour)}}}, // no symptom start: its evaluation time
	}
	from, to, ok := packWindow(fs)
	if !ok || !from.Equal(t0.Add(10*time.Hour-sliceBefore)) || !to.Equal(t0.Add(11*time.Hour+sliceAfter)) {
		t.Fatalf("window %v..%v %v", from, to, ok)
	}
	if _, _, ok := packWindow(nil); ok {
		t.Fatal("no incident: no window")
	}

	src := t.TempDir()
	for i := 0; i < 6; i++ { // 2h blocks 00-02 … 10-12
		writeBlock(t, src, fmt.Sprintf("B%d", i), t0.Add(time.Duration(2*i)*time.Hour), t0.Add(time.Duration(2*i+2)*time.Hour))
	}
	for _, d := range []string{"wal", "chunks_head"} {
		_ = os.MkdirAll(filepath.Join(src, d), 0o755)
	}
	_ = writeCopyMeta(src, t0.UnixMilli())
	// 07:00 .. 11:30: blocks 06-08, 08-10, 10-12; within the last block → no head
	got, err := tsdbParts(src, t0.Add(7*time.Hour), t0.Add(11*time.Hour+30*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"B3", "B4", "B5", copyMetaFile}; !reflect.DeepEqual(got, want) {
		t.Errorf("parts %v, want %v", got, want)
	}
	// past the last block: the head too
	got, _ = tsdbParts(src, t0.Add(11*time.Hour), t0.Add(13*time.Hour))
	if want := []string{"B5", "chunks_head", copyMetaFile, "wal"}; !reflect.DeepEqual(got, want) {
		t.Errorf("parts %v, want %v", got, want)
	}
}

// pack → unpack gives the covering parts under <replay>/tsdb-keep/<id>, where tsdbDir finds them; a copy the replay
// directory already has is not overwritten.
func TestPackUnpackRoundTrip(t *testing.T) {
	if _, err := exec.LookPath("tar"); err != nil {
		t.Skip("no tar")
	}
	t0 := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	src := t.TempDir()
	writeBlock(t, src, "old", t0, t0.Add(2*time.Hour))
	writeBlock(t, src, "new", t0.Add(8*time.Hour), t0.Add(10*time.Hour))
	_ = os.MkdirAll(filepath.Join(src, "wal"), 0o755)
	_ = os.WriteFile(filepath.Join(src, "wal", "00000001"), []byte("samples"), 0o644)
	fixtures := t.TempDir()
	p, err := packTSDB(context.Background(), src, fixtures, "2026-12-17-1100", t0.Add(7*time.Hour), t0.Add(11*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	replay := t.TempDir()
	ids, err := unpackFixtureTSDB(context.Background(), fixtures, replay)
	if err != nil || len(ids) != 1 || ids[0] != "2026-12-17-1100" {
		t.Fatalf("unpack %v %v (pack %s)", ids, err, p)
	}
	dir := tsdbDir(replay, "2026-12-17-1100")
	if dir != filepath.Join(replay, "tsdb-keep", "2026-12-17-1100") {
		t.Fatalf("tsdbDir %s", dir)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "wal", "00000001")); err != nil || string(b) != "samples" {
		t.Errorf("wal: %q %v", b, err)
	}
	if !dirExists(filepath.Join(dir, "new")) || dirExists(filepath.Join(dir, "old")) {
		t.Errorf("blocks: want only the covering one")
	}
	if ids, _ := unpackFixtureTSDB(context.Background(), fixtures, replay); len(ids) != 0 {
		t.Errorf("unpacked again: %v", ids)
	}
}
