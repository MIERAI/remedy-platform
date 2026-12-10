package main

// Hot-spare lanes (2026-12-11). A run has `-lanes` workers (scenarios at once) and `-spare` more lanes than that: a
// lane whose scenario ended goes to a resetter at once, and the next scenario takes a lane that is already reset
// instead of waiting for its own to be (a reset is 60-120 s, a scenario 5 minutes: with a spare lane the reset is
// hidden behind the other lane's scenario). A lane taken from the pool still goes through resetClean, which skips the
// reset only if the clean stamp, the pods, the gitops tree, the overlay and the gate all agree (stamp.go), so a spare
// lane is as clean as a freshly reset one, and the same scenarios see the same room. The one difference is its age at
// the injection: up to ZOO_SPARE_MAX_AGE (default 10m) instead of the 1-3 minutes after a reset, because it waited.
// ZOO_RESET_SKIP is on for such a run (the take-up check is the skip check).

import (
	"log"
	"os"
	"strconv"
	"sync"
	"time"
)

type poolLane struct {
	r       *runner
	readyAt time.Time
}

type lanePool struct {
	mu    sync.Mutex
	cond  *sync.Cond
	ready []*poolLane // reset lanes, the most recently reset last
	dirty chan *poolLane
	wg    sync.WaitGroup
	reset func(*poolLane) error
	now   func() time.Time
}

// newLanePool starts `resetters` goroutines; every lane starts as "unknown" and is reset (or skipped) first.
func newLanePool(lanes []*poolLane, resetters int, reset func(*poolLane) error) *lanePool {
	p := &lanePool{dirty: make(chan *poolLane, len(lanes)), reset: reset, now: time.Now}
	p.cond = sync.NewCond(&p.mu)
	for i := 0; i < max(resetters, 1); i++ {
		p.wg.Add(1)
		go p.resetter()
	}
	for _, l := range lanes {
		p.dirty <- l
	}
	return p
}

func (p *lanePool) resetter() {
	defer p.wg.Done()
	for l := range p.dirty {
		if err := p.reset(l); err != nil {
			log.Printf("pool: reset of %s: %v (the scenario that takes it resets it again)", l.r.ns, err)
		}
		p.mu.Lock()
		l.readyAt = p.now()
		p.ready = append(p.ready, l)
		p.cond.Signal()
		p.mu.Unlock()
	}
}

// take: the lane that was reset most recently (the youngest room), waiting until one is ready.
func (p *lanePool) take() *poolLane {
	p.mu.Lock()
	defer p.mu.Unlock()
	for len(p.ready) == 0 {
		p.cond.Wait()
	}
	l := p.ready[len(p.ready)-1]
	p.ready = p.ready[:len(p.ready)-1]
	return l
}

// give: the scenario on l ended; l goes to a resetter. Never blocks: the channel holds every lane.
func (p *lanePool) give(l *poolLane) { p.dirty <- l }

// close waits until every lane given back is reset. Call it once, after the last give.
func (p *lanePool) close() {
	close(p.dirty)
	p.wg.Wait()
}

// readyCount: lanes reset and not taken (tests, the log).
func (p *lanePool) readyCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.ready)
}

// spareMaxAge: how old a spare lane's clean stamp may be when a scenario takes it.
func spareMaxAge() time.Duration {
	if d, err := time.ParseDuration(os.Getenv("ZOO_SPARE_MAX_AGE")); err == nil && d > 0 {
		return d
	}
	return 10 * time.Minute
}

// spareResetters: lanes reset at the same time (each reset restarts the pods of a namespace).
func spareResetters() int {
	n := 2
	if v := os.Getenv("ZOO_SPARE_RESET_PARALLEL"); v != "" {
		if x, err := strconv.Atoi(v); err == nil && x > 0 {
			n = x
		}
	}
	return n
}
