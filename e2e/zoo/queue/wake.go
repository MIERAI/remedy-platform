package main

// The controller sleeps between ticks, but not blindly: a change that needs a tick wakes it within a second
// (2026-12-11: a job added to the jobs file waited up to a whole poll interval, 60 s, before anything looked at it).

import (
	"context"
	"os"
	"path/filepath"
	"time"
)

// waker watches what asks for a tick: the jobs file (mtime), the stop and kick files and the cancel requests in the
// state directory.
type waker struct {
	jobs, state string
	seen        time.Time
	step        time.Duration
}

func newWaker(jobsFile, stateDir string) *waker {
	return &waker{jobs: jobsFile, state: stateDir, step: time.Second}
}

func mtime(p string) time.Time {
	if fi, err := os.Stat(p); err == nil {
		return fi.ModTime()
	}
	return time.Time{}
}

// mark remembers the jobs file as it is now; call it before a tick.
func (w *waker) mark() { w.seen = mtime(w.jobs) }

// pending: something asks for a tick right now. A KICK file is consumed.
func (w *waker) pending() bool {
	if !mtime(w.jobs).Equal(w.seen) {
		return true
	}
	for _, f := range []string{"STOP", "STOP-NOWAIT"} {
		if _, err := os.Stat(filepath.Join(w.state, f)); err == nil {
			return true
		}
	}
	if es, err := os.ReadDir(cancelDir(w.state)); err == nil && len(es) > 0 {
		return true
	}
	if err := os.Remove(filepath.Join(w.state, "KICK")); err == nil {
		return true
	}
	return false
}

// wait sleeps up to d, or until pending() says a tick is wanted. false = ctx is done.
func (w *waker) wait(ctx context.Context, d time.Duration) bool {
	end := time.Now().Add(d)
	for {
		if ctx.Err() != nil {
			return false
		}
		if w.pending() {
			return true
		}
		left := time.Until(end)
		if left <= 0 {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(min(left, w.step)):
		}
	}
}
