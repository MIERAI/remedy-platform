package main

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testLanes(n int) []*poolLane {
	var ls []*poolLane
	for i := 0; i < n; i++ {
		ls = append(ls, &poolLane{r: &runner{ns: "ns" + string(rune('a'+i))}})
	}
	return ls
}

// Every lane is reset first; take waits for the first one that is ready.
func TestPoolResetsEveryLaneFirst(t *testing.T) {
	var resets sync.Map
	p := newLanePool(testLanes(3), 2, func(l *poolLane) error {
		time.Sleep(20 * time.Millisecond)
		n, _ := resets.LoadOrStore(l.r.ns, new(int32))
		atomic.AddInt32(n.(*int32), 1)
		return nil
	})
	l := p.take()
	if l == nil {
		t.Fatal("no lane")
	}
	p.give(l)
	p.close()
	count := 0
	resets.Range(func(_, v any) bool { count += int(*v.(*int32)); return true })
	if count != 4 { // three first resets, one after give
		t.Errorf("resets %d, want 4", count)
	}
}

// A lane that was given back is not taken before its reset is done; the youngest ready lane is taken first.
func TestPoolNeverHandsOutALaneBeingReset(t *testing.T) {
	var mu sync.Mutex
	resetting := map[string]bool{}
	var bad atomic.Int32
	p := newLanePool(testLanes(2), 2, func(l *poolLane) error {
		mu.Lock()
		resetting[l.r.ns] = true
		mu.Unlock()
		time.Sleep(30 * time.Millisecond)
		mu.Lock()
		resetting[l.r.ns] = false
		mu.Unlock()
		return nil
	})
	for i := 0; i < 6; i++ {
		l := p.take()
		mu.Lock()
		if resetting[l.r.ns] {
			bad.Add(1)
		}
		mu.Unlock()
		time.Sleep(5 * time.Millisecond)
		p.give(l)
	}
	p.close()
	if bad.Load() != 0 {
		t.Errorf("a lane in the middle of its reset was handed out %d times", bad.Load())
	}
}

func TestPoolTakesTheYoungestLane(t *testing.T) {
	ls := testLanes(2)
	now := time.Date(2026, 12, 11, 4, 0, 0, 0, time.UTC)
	p := &lanePool{dirty: make(chan *poolLane, 2), now: func() time.Time { return now }}
	p.cond = sync.NewCond(&p.mu)
	p.ready = []*poolLane{ls[0], ls[1]} // ls[1] was reset last
	if got := p.take(); got != ls[1] {
		t.Error("the most recently reset lane must be taken first")
	}
	if p.readyCount() != 1 {
		t.Error("ready count")
	}
}

// The point of it: one worker, two lanes, a reset as long as half a scenario. Without a spare lane every scenario waits
// for its own reset; with one the resets hide behind the scenarios.
func TestPoolHidesTheResets(t *testing.T) {
	const scenario, reset, n = 60 * time.Millisecond, 40 * time.Millisecond, 5
	run := func(lanes int) time.Duration {
		t0 := time.Now()
		p := newLanePool(testLanes(lanes), 2, func(*poolLane) error { time.Sleep(reset); return nil })
		for i := 0; i < n; i++ {
			l := p.take()
			time.Sleep(scenario)
			p.give(l)
		}
		p.close()
		return time.Since(t0)
	}
	one, two := run(1), run(2)
	// one lane: n*(scenario+reset) + the first reset; two lanes: about n*scenario + the first reset + the last reset
	if two >= one {
		t.Errorf("a spare lane must hide resets: 1 lane %v, 2 lanes %v", one, two)
	}
	if want := time.Duration(n)*scenario + 2*reset + 40*time.Millisecond; two > want {
		t.Errorf("2 lanes took %v, more than %v", two, want)
	}
}

func TestSpareSettings(t *testing.T) {
	t.Setenv("ZOO_SPARE_MAX_AGE", "")
	if spareMaxAge() != 10*time.Minute {
		t.Error("default max age")
	}
	t.Setenv("ZOO_SPARE_MAX_AGE", "3m")
	if spareMaxAge() != 3*time.Minute {
		t.Error("3m")
	}
	t.Setenv("ZOO_SPARE_MAX_AGE", "-1m")
	if spareMaxAge() != 10*time.Minute {
		t.Error("negative falls back")
	}
	t.Setenv("ZOO_SPARE_RESET_PARALLEL", "")
	if spareResetters() != 2 {
		t.Error("default resetters")
	}
	t.Setenv("ZOO_SPARE_RESET_PARALLEL", "3")
	if spareResetters() != 3 {
		t.Error("3 resetters")
	}
	t.Setenv("ZOO_SPARE_RESET_PARALLEL", "zero")
	if spareResetters() != 2 {
		t.Error("garbage falls back")
	}
}
