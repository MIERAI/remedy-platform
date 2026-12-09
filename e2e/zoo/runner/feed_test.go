package main

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func feedFixture(t *testing.T) (dir string, resolve func(string) *Scenario) {
	dir = t.TempDir()
	known := map[string]*Scenario{}
	for _, id := range []string{"a", "b", "c", "d"} {
		known[id] = &Scenario{ID: id}
	}
	return dir, func(id string) *Scenario { return known[id] }
}

func appendLine(t *testing.T, file, s string) {
	t.Helper()
	f, err := os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(s); err != nil {
		t.Fatal(err)
	}
}

func readIdle(t *testing.T, file string) string {
	t.Helper()
	b, _ := os.ReadFile(file)
	return string(b)
}

// waitFor polls cond for up to 2 s.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func TestLaneFeedWithoutFeedFileIsTheList(t *testing.T) {
	f := newLaneFeed([]*Scenario{{ID: "a"}, {ID: "b"}}, 2, "", "", "", nil, time.Millisecond, time.Hour)
	if s := f.next(); s == nil || s.ID != "a" {
		t.Fatalf("first %v", s)
	}
	if s := f.next(); s == nil || s.ID != "b" {
		t.Fatalf("second %v", s)
	}
	if s := f.next(); s != nil {
		t.Fatalf("no feed: the lane must end, got %s", s.ID)
	}
}

// Two lanes: the list first, then fed ids, each line taken once across lanes; a partial line waits; END ends the
// waiting lanes; the idle file follows.
func TestLaneFeedOffsetIdleAndEnd(t *testing.T) {
	dir, resolve := feedFixture(t)
	feedF, idleF := filepath.Join(dir, "feed"), filepath.Join(dir, "idle")
	appendLine(t, feedF, "")
	f := newLaneFeed([]*Scenario{{ID: "a"}}, 2, feedF, idleF, filepath.Join(dir, "stop"), resolve, 5*time.Millisecond, time.Hour)
	if got := readIdle(t, idleF); got != "idle=0\nlanes=2\ntaken=0\n" {
		t.Fatalf("initial idle file %q", got)
	}
	if s := f.next(); s.ID != "a" {
		t.Fatal("list first")
	}
	var mu sync.Mutex
	var got []string
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for s := f.next(); s != nil; s = f.next() {
				mu.Lock()
				got = append(got, s.ID)
				mu.Unlock()
			}
		}()
	}
	waitFor(t, "both lanes idle", func() bool { return strings.HasPrefix(readIdle(t, idleF), "idle=2\n") })
	appendLine(t, feedF, "b\nzz\nc") // c is still being written
	waitFor(t, "b taken", func() bool { mu.Lock(); defer mu.Unlock(); return len(got) == 1 })
	waitFor(t, "idle file after b", func() bool { return readIdle(t, idleF) == "idle=2\nlanes=2\ntaken=2\n" })
	appendLine(t, feedF, "\nd\n")
	waitFor(t, "c and d taken", func() bool { mu.Lock(); defer mu.Unlock(); return len(got) == 3 })
	appendLine(t, feedF, "END\n")
	wg.Wait()
	if strings.Join(got, ",") != "b,c,d" && strings.Join(got, ",") != "b,d,c" {
		t.Errorf("fed scenarios %v (each once; unknown zz skipped)", got)
	}
	if s := readIdle(t, idleF); s != "idle=2\nlanes=2\ntaken=5\n" {
		t.Errorf("idle file at the end %q", s)
	}
}

func TestLaneFeedStopFile(t *testing.T) {
	dir, resolve := feedFixture(t)
	feedF, stop := filepath.Join(dir, "feed"), filepath.Join(dir, "stop")
	f := newLaneFeed(nil, 1, feedF, "", stop, resolve, 5*time.Millisecond, time.Hour)
	done := make(chan *Scenario)
	go func() { done <- f.next() }()
	time.Sleep(20 * time.Millisecond)
	appendLine(t, stop, "")
	select {
	case s := <-done:
		if s != nil {
			t.Errorf("stop: got %s", s.ID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stop file did not end the waiting lane")
	}
}

// the safety net counts only while every lane is idle: a lane waiting next to a busy one does not time out
func TestLaneFeedIdleTimeoutOnlyWhenAllLanesIdle(t *testing.T) {
	dir, resolve := feedFixture(t)
	feedF := filepath.Join(dir, "feed")
	f := newLaneFeed([]*Scenario{{ID: "a"}}, 2, feedF, "", "", resolve, 5*time.Millisecond, 60*time.Millisecond)
	_ = f.next() // lane 1 busy with a
	done := make(chan *Scenario)
	go func() { done <- f.next() }() // lane 2 waits
	select {
	case <-done:
		t.Fatal("lane 2 timed out while lane 1 was busy")
	case <-time.After(200 * time.Millisecond):
	}
	start := time.Now()
	if s := f.next(); s != nil { // lane 1 free too: both idle, the timeout runs
		t.Fatalf("got %s", s.ID)
	}
	if s := <-done; s != nil {
		t.Fatalf("got %s", s.ID)
	}
	if time.Since(start) < 50*time.Millisecond {
		t.Error("ended before the idle timeout")
	}
}
