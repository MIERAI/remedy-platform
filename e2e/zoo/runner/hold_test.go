package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWaitHold(t *testing.T) {
	p := filepath.Join(t.TempDir(), "hold")
	t.Setenv("ZOO_HOLD_FILE", p)
	t0 := time.Now()
	waitHold(context.Background(), "x") // no file: returns at once
	if time.Since(t0) > time.Second {
		t.Fatal("waited without a hold file")
	}
	if err := os.WriteFile(p, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	waitHold(ctx, "x") // held until the context ends
	if time.Since(t0) < 150*time.Millisecond {
		t.Fatal("did not wait while the hold file exists")
	}
}
