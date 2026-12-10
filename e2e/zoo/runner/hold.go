package main

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"time"
)

// holdFile: while this file exists no scenario starts (ZOO_HOLD_FILE, default ~/.zoo-hold). A scenario already
// running is never interrupted; the next one waits. For when the machine or the model's GPU is needed for
// something else for a while: create the file, remove it to go on.
func holdFile() string {
	if p := os.Getenv("ZOO_HOLD_FILE"); p != "" {
		return p
	}
	h, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(h, ".zoo-hold")
}

// waitHold blocks while the hold file exists (or ctx ends).
func waitHold(ctx context.Context, id string) {
	p := holdFile()
	if p == "" {
		return
	}
	if _, err := os.Stat(p); err != nil {
		return
	}
	log.Printf("%s: held (%s exists), waiting", id, p)
	t0 := time.Now()
	for ctx.Err() == nil {
		if _, err := os.Stat(p); err != nil {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(15 * time.Second):
		}
	}
	log.Printf("%s: hold released after %s", id, time.Since(t0).Round(time.Second))
}
