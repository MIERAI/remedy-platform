package main

import (
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"sync"
	"time"
)

// laneFeed hands the next scenario to a free lane. First the scenarios of the command line, in order; then, when a
// feed file is set (ZOO_FEED_FILE), the scenario ids the queue controller appends to it, one per line.
//
// 2026-12-09: a queue batch was a fixed list; once its list was empty a lane idled until the other lane's scenario
// ended (a control observes for up to 40 minutes), and a cluster's second lane idled until the batch ended: 13 lanes
// on 7 clusters did ~13 scenarios an hour. With the feed a free lane says so (ZOO_IDLE_FILE) and the controller gives
// it the next pending scenario of the same job right away, also of other tasks of that job.
//
// A waiting lane ends when the feed has a line END (nothing more will come), when the stop file exists, or as a safety
// net when every lane has waited idleTimeout without a new line (the controller is gone).
type laneFeed struct {
	mu       sync.Mutex
	list     []*Scenario // the command line's scenarios not yet taken
	queue    []*Scenario // fed scenarios not yet taken
	feedFile string      // "" = no feed: a lane ends when the list is empty
	idleFile string
	stopFile string
	resolve  func(id string) *Scenario // nil = unknown id

	lanes       int
	idle        int // lanes waiting for a scenario, or ended
	taken       int // non-empty feed lines consumed (ids, unknown ids and END)
	offset      int64
	ended       bool // END seen
	quietSince  time.Time
	poll        time.Duration
	idleTimeout time.Duration
	now         func() time.Time
	lastIdle    string
}

func newLaneFeed(list []*Scenario, lanes int, feedFile, idleFile, stopFile string, resolve func(string) *Scenario,
	poll, idleTimeout time.Duration) *laneFeed {
	f := &laneFeed{list: list, lanes: max(lanes, 1), feedFile: feedFile, idleFile: idleFile, stopFile: stopFile,
		resolve: resolve, poll: poll, idleTimeout: idleTimeout, now: time.Now}
	f.writeIdle()
	return f
}

// next blocks until there is a scenario for the calling lane; nil = the lane ends. A lane calls it each time it is free.
func (f *laneFeed) next() *Scenario {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.list) > 0 {
		s := f.list[0]
		f.list = f.list[1:]
		return s
	}
	if f.feedFile == "" {
		return nil
	}
	f.idle++
	f.quietSince = f.now()
	f.writeIdle()
	for {
		f.read()
		if len(f.queue) > 0 { // after a stop the scenario is still handed out: the start gate skips it and records it unrun
			s := f.queue[0]
			f.queue = f.queue[1:]
			f.idle--
			f.writeIdle()
			return s
		}
		if f.ended || exists(f.stopFile) || (f.idle >= f.lanes && f.now().Sub(f.quietSince) >= f.idleTimeout) {
			return nil // the lane stays counted idle
		}
		f.mu.Unlock()
		time.Sleep(f.poll)
		f.mu.Lock()
	}
}

// read takes the complete new lines of the feed file (a line being written is left for the next read).
func (f *laneFeed) read() {
	fh, err := os.Open(f.feedFile)
	if err != nil {
		return
	}
	defer fh.Close()
	if _, err := fh.Seek(f.offset, io.SeekStart); err != nil {
		return
	}
	b, err := io.ReadAll(fh)
	if err != nil {
		return
	}
	end := strings.LastIndexByte(string(b), '\n')
	if end < 0 {
		return
	}
	f.offset += int64(end + 1)
	for _, l := range strings.Split(string(b[:end]), "\n") {
		id := strings.TrimSpace(l)
		if id == "" {
			continue
		}
		f.taken++
		f.quietSince = f.now()
		if id == "END" {
			f.ended = true
			continue
		}
		var s *Scenario
		if f.resolve != nil {
			s = f.resolve(id)
		}
		if s == nil {
			log.Printf("feed: no scenario %s in this set (skipped)", id)
			continue
		}
		log.Printf("feed: %s", id)
		f.queue = append(f.queue, s)
	}
	f.writeIdle()
}

// writeIdle rewrites the idle file when its content changes (temp file + rename: the controller never reads half).
func (f *laneFeed) writeIdle() {
	if f.idleFile == "" {
		return
	}
	s := fmt.Sprintf("idle=%d\nlanes=%d\ntaken=%d\n", f.idle, f.lanes, f.taken)
	if s == f.lastIdle {
		return
	}
	tmp := f.idleFile + ".tmp"
	if err := os.WriteFile(tmp, []byte(s), 0o644); err != nil {
		log.Printf("idle file: %v", err)
		return
	}
	if err := os.Rename(tmp, f.idleFile); err != nil {
		log.Printf("idle file: %v", err)
		return
	}
	f.lastIdle = s
}

func exists(f string) bool {
	if f == "" {
		return false
	}
	_, err := os.Stat(f)
	return err == nil
}

// feedIdleTimeout: ZOO_FEED_IDLE_TIMEOUT (a Go duration), default 3 minutes.
func feedIdleTimeout() time.Duration {
	if d, err := time.ParseDuration(os.Getenv("ZOO_FEED_IDLE_TIMEOUT")); err == nil && d > 0 {
		return d
	}
	return 3 * time.Minute
}
