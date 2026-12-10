package main

import (
	"os"
	"testing"
	"time"
)

func TestExclusiveLast(t *testing.T) {
	in := []*Scenario{{ID: "a"}, {ID: "x", Exclusive: true}, {ID: "b"}, {ID: "y", Exclusive: true}, {ID: "c"}}
	got := exclusiveLast(in)
	want := []string{"a", "b", "c", "x", "y"}
	if len(got) != len(want) {
		t.Fatalf("len %d, want %d", len(got), len(want))
	}
	for i, s := range got {
		if s.ID != want[i] {
			t.Errorf("got[%d] = %s, want %s", i, s.ID, want[i])
		}
	}
}

func TestStartGate(t *testing.T) {
	d := t.TempDir()
	stop, unrun, hold := d+"/stop", d+"/unrun.txt", d+"/hold"
	g := startGate(time.Time{}, stop, unrun, hold, 10*time.Millisecond)
	if g(&Scenario{ID: "a"}) {
		t.Fatal("no stop file: a must start")
	}
	// hold: waits until the hold file is gone
	os.WriteFile(hold, nil, 0o644)
	done := make(chan bool)
	go func() { done <- g(&Scenario{ID: "b"}) }()
	select {
	case <-done:
		t.Fatal("b started while the hold file is present")
	case <-time.After(50 * time.Millisecond):
	}
	os.Remove(hold)
	if <-done {
		t.Fatal("b skipped after the hold ended")
	}
	// stop: every later scenario is skipped and recorded
	os.WriteFile(stop, nil, 0o644)
	if !g(&Scenario{ID: "c"}) || !g(&Scenario{ID: "d"}) {
		t.Fatal("stop marker: c and d must be skipped")
	}
	b, _ := os.ReadFile(unrun)
	if string(b) != "c\nd\n" {
		t.Errorf("unrun = %q", b)
	}
	// a past deadline skips too
	if !startGate(time.Now().Add(-time.Minute), "", "", "", time.Millisecond)(&Scenario{ID: "e"}) {
		t.Error("past deadline: e must be skipped")
	}
}

func TestOnlyPending(t *testing.T) {
	for _, c := range []struct {
		ps   []string
		want bool
	}{
		{nil, false},
		{[]string{"alert KubeContainerWaiting pod=report-1 (pending)"}, true},
		{[]string{"alert KubeContainerWaiting pod=report-1 (pending)", "alert X (pending)"}, true},
		{[]string{"alert KubeContainerWaiting pod=report-1 (firing)"}, false},
		{[]string{"alert A (pending)", "leftover object configmap/x (not declared)"}, false},
		{[]string{"3 events from before the reset"}, false},
	} {
		if got := onlyPending(c.ps); got != c.want {
			t.Errorf("onlyPending(%q) = %v, want %v", c.ps, got, c.want)
		}
	}
}
