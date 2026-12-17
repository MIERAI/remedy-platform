package main

// The run's TSDB packed next to its fixtures (ZOO_FIXTURE_TSDB=on): the per-run TSDB copy stays on the machine and is
// pruned after 7 runs, so a fixture that names it is replayable only there and only for a while. With the switch on,
// recordFixtures packs the part of the copy that covers the run's incidents — the persisted 2h blocks overlapping
// [first symptom − sliceBefore, last diagnosis + sliceAfter] plus the head (wal, chunks_head) when the window reaches
// past the last block — into <out>/fixtures/<id>.tsdb.tar.xz (gzip where there is no xz): one file per run, covering
// every scenario of it (they all ran against the same Prometheus). The queue collects it with the batch's results.
// A replay unpacks it into <replay>/tsdb-keep/<id> (never pruned), where tsdbDir finds it.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const packSuffix = ".tsdb.tar" // + .xz | .gz

func fixtureTSDBOn() bool { return strings.TrimSpace(os.Getenv("ZOO_FIXTURE_TSDB")) == "on" }

// packWindow: the time the fixtures' incidents need — from the earliest symptom start (else evaluation time) minus
// sliceBefore to the latest evaluation time plus sliceAfter. ok false: no incident.
func packWindow(fs []Fixture) (from, to time.Time, ok bool) {
	for _, f := range fs {
		for _, in := range f.Incidents {
			start := in.Symptom.StartsAt
			if start.IsZero() || (!in.EvalAt.IsZero() && in.EvalAt.Before(start)) {
				start = in.EvalAt
			}
			end := in.EvalAt
			if end.IsZero() {
				end = start
			}
			if start.IsZero() {
				continue
			}
			if !ok || start.Before(from) {
				from = start
			}
			if !ok || end.After(to) {
				to = end
			}
			ok = true
		}
	}
	return from.Add(-sliceBefore), to.Add(sliceAfter), ok
}

// tsdbParts: the entries of the TSDB directory src that cover from..to — the blocks overlapping it, the head
// (wal, chunks_head) when to is past the last block (or there is none), and the copy's meta file.
func tsdbParts(src string, from, to time.Time) ([]string, error) {
	metas, err := filepath.Glob(filepath.Join(src, "*", "meta.json"))
	if err != nil {
		return nil, err
	}
	var parts []string
	var last int64
	for _, m := range metas {
		b, err := os.ReadFile(m)
		if err != nil {
			return nil, err
		}
		var meta struct {
			MinTime int64 `json:"minTime"`
			MaxTime int64 `json:"maxTime"`
		}
		if err := json.Unmarshal(b, &meta); err != nil {
			return nil, fmt.Errorf("%s: %w", m, err)
		}
		last = max(last, meta.MaxTime)
		if meta.MaxTime < from.UnixMilli() || meta.MinTime > to.UnixMilli() {
			continue
		}
		parts = append(parts, filepath.Base(filepath.Dir(m)))
	}
	if to.UnixMilli() > last {
		for _, d := range []string{"wal", "chunks_head"} {
			if dirExists(filepath.Join(src, d)) {
				parts = append(parts, d)
			}
		}
	}
	if len(parts) == 0 {
		return nil, fmt.Errorf("nothing in %s covers %s..%s", src, from.Format(time.RFC3339), to.Format(time.RFC3339))
	}
	if _, err := os.Stat(filepath.Join(src, copyMetaFile)); err == nil {
		parts = append(parts, copyMetaFile)
	}
	sort.Strings(parts)
	return parts, nil
}

// packTSDB writes the parts of src covering from..to to dir/<id>.tsdb.tar.xz (gzip without xz) and returns its path.
func packTSDB(ctx context.Context, src, dir, id string, from, to time.Time) (string, error) {
	parts, err := tsdbParts(src, from, to)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	comp, ext := "gzip -1", ".gz"
	if _, err := exec.LookPath("xz"); err == nil {
		comp, ext = "xz -1 -T0", ".xz"
	}
	dst := filepath.Join(dir, id+packSuffix+ext)
	tmp := dst + ".part"
	args := make([]string, len(parts))
	for i, p := range parts {
		args[i] = shellQuote(p)
	}
	cmd := fmt.Sprintf("tar -C %s -cf - %s | %s > %s", shellQuote(src), strings.Join(args, " "), comp, shellQuote(tmp))
	if out, err := exec.CommandContext(ctx, "bash", "-o", "pipefail", "-c", cmd).CombinedOutput(); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("pack tsdb: %v: %s", err, tail(string(out), 300))
	}
	return dst, os.Rename(tmp, dst)
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// packRunTSDB: after makeFixtures, the run's TSDB copy id packed for the fixtures that name it (the others were
// not covered by the copy).
func packRunTSDB(ctx context.Context, replayDir, fixturesDir, id string, made []string) (string, error) {
	var fs []Fixture
	for _, p := range made {
		b, err := os.ReadFile(p)
		if err != nil {
			return "", err
		}
		var f Fixture
		if err := json.Unmarshal(b, &f); err != nil {
			return "", fmt.Errorf("%s: %w", p, err)
		}
		if f.TSDB == id {
			fs = append(fs, f)
		}
	}
	from, to, ok := packWindow(fs)
	if !ok {
		return "", fmt.Errorf("no fixture is covered by tsdb copy %s", id)
	}
	return packTSDB(ctx, tsdbDir(replayDir, id), fixturesDir, id, from, to)
}

// unpackFixtureTSDB: every <id>.tsdb.tar.{xz,gz} in fixturesDir whose copy the replay directory does not have is
// unpacked into <replay>/tsdb-keep/<id>. Returns the ids unpacked.
func unpackFixtureTSDB(ctx context.Context, fixturesDir, replayDir string) ([]string, error) {
	packs, err := filepath.Glob(filepath.Join(fixturesDir, "*"+packSuffix+".*"))
	if err != nil {
		return nil, err
	}
	var done []string
	for _, p := range packs {
		base := filepath.Base(p)
		ext := filepath.Ext(base)
		if ext != ".xz" && ext != ".gz" {
			continue
		}
		id := strings.TrimSuffix(base, packSuffix+ext)
		if id == "" || dirExists(filepath.Join(replayDir, "tsdb", id)) || dirExists(filepath.Join(replayDir, "tsdb-keep", id)) {
			continue
		}
		dst := filepath.Join(replayDir, "tsdb-keep", id)
		tmp := dst + ".part"
		_ = os.RemoveAll(tmp)
		if err := os.MkdirAll(tmp, 0o755); err != nil {
			return done, err
		}
		flag := "-xzf"
		if ext == ".xz" {
			flag = "-xJf"
		}
		if out, err := exec.CommandContext(ctx, "tar", "-C", tmp, flag, p).CombinedOutput(); err != nil {
			_ = os.RemoveAll(tmp)
			return done, fmt.Errorf("unpack %s: %v: %s", p, err, tail(string(out), 300))
		}
		if err := os.Rename(tmp, dst); err != nil {
			return done, err
		}
		done = append(done, id)
	}
	return done, nil
}
