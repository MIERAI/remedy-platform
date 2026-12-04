package main

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"time"
)

// Prometheus watchdog (2026-12-04: a live run lost its port-forward for most of the scenario — the node was under
// disk pressure and Prometheus was evicted — and every diagnosis gave up on "connection refused"). During a scenario the
// port-forward is checked every promCheck and restarted when it is down; when Prometheus stays unreachable longer than
// promDownLimit the scenario is aborted as invalid instead of being scored. Before the injection, a node with
// DiskPressure / MemoryPressure makes the scenario invalid (it would evict what the scenario measures).
const (
	promCheck     = 5 * time.Second
	promDownLimit = 60 * time.Second
)

type promWatch struct {
	mu    sync.Mutex
	since time.Time // zero = reachable
	done  chan struct{}
	once  sync.Once
}

func (w *promWatch) downFor() time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.since.IsZero() {
		return 0
	}
	return time.Since(w.since)
}

func (w *promWatch) stop() { w.once.Do(func() { close(w.done) }) }

// watchProm starts the watchdog for one scenario.
func (r *runner) watchProm(ctx context.Context) *promWatch {
	w := &promWatch{done: make(chan struct{})}
	go func() {
		t := time.NewTicker(promCheck)
		defer t.Stop()
		for {
			err := r.ensurePF() // restarts the port-forward when it is down
			w.mu.Lock()
			switch {
			case err == nil:
				w.since = time.Time{}
			case w.since.IsZero():
				w.since = time.Now()
			}
			w.mu.Unlock()
			select {
			case <-w.done:
				return
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	return w
}

// nodePressure: "" when no node reports DiskPressure / MemoryPressure / PIDPressure, else which.
func (r *runner) nodePressure(ctx context.Context) string {
	out, err := r.kubectl(ctx, "get", "nodes", "-o", "json")
	if err != nil {
		return ""
	}
	return pressure([]byte(out))
}

func pressure(b []byte) string {
	var l struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Status struct {
				Conditions []struct {
					Type, Status string
				} `json:"conditions"`
			} `json:"status"`
		} `json:"items"`
	}
	if json.Unmarshal(b, &l) != nil {
		return ""
	}
	var bad []string
	for _, n := range l.Items {
		for _, c := range n.Status.Conditions {
			if strings.HasSuffix(c.Type, "Pressure") && c.Status == "True" {
				bad = append(bad, n.Metadata.Name+" "+c.Type)
			}
		}
	}
	return strings.Join(bad, ", ")
}
