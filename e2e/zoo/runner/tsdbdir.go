package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

// tsdbDir: where a TSDB copy is. A live run keeps the 7 newest copies under <replay>/tsdb (pruneTSDB); a copy an
// operator wants to keep for a fixture is moved or copied to <replay>/tsdb-keep, which is never pruned (2026-12-09:
// the copies of a day's baseline were pruned by the day's later runs while their fixtures still named them).
func tsdbDir(replayDir, id string) string {
	p := filepath.Join(replayDir, "tsdb", id)
	if _, err := os.Stat(p); err == nil {
		return p
	}
	if k := filepath.Join(replayDir, "tsdb-keep", id); dirExists(k) {
		return k
	}
	return p
}

func dirExists(p string) bool { fi, err := os.Stat(p); return err == nil && fi.IsDir() }

// dockerUser: run the replay Prometheus as the caller on Linux. The image runs as nobody and could not open the
// copy (owned by the zoo user, 0755): "open /prometheus/queries.active: permission denied" (2026-12-09, WSL). Docker
// Desktop (macOS) maps file ownership itself and needs nothing.
func dockerUser() []string {
	if runtime.GOOS == "darwin" {
		return nil
	}
	return []string{"--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())}
}
