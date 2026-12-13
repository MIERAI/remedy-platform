package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// flakyTr fails the first fails probes of each machine, then answers like fakeTr.
type flakyTr struct {
	fakeTr
	fails map[string]int
}

func (f *flakyTr) Run(ctx context.Context, m *Machine, s string) (string, error) {
	if strings.Contains(s, "free_mb=") && f.fails[m.Label] > 0 {
		f.fails[m.Label]--
		return "", errors.New("exit status 1: wsl: the service is busy")
	}
	return f.fakeTr.Run(ctx, m, s)
}

func TestProbeRetriesOnceAndLogsWhy(t *testing.T) {
	cfg := testCfg(t)
	cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
	tr := &flakyTr{fails: map[string]int{"m1": 1, "m2": 2}}
	e := newEngine(t, cfg, tr, "2026-12-08 14:00")
	var logs []string
	e.logf = func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }
	_, err := e.Tick(context.Background())
	must(t, err)
	if s := e.st.Machines[clusterKey("m1", "c1")].State; s == StUnreachable {
		t.Errorf("m1: one failure then a good probe: %s", s)
	}
	if s := e.st.Machines[clusterKey("m2", "c1")]; s.State != StUnreachable || !strings.Contains(s.Reason, "service is busy") {
		t.Errorf("m2: two failures: %+v", s)
	}
	all := strings.Join(logs, "\n")
	for _, want := range []string{"probe of m1/c1 failed (exit status 1: wsl: the service is busy), retrying", "m2/c1 unreachable (failed twice): exit status 1: wsl: the service is busy"} {
		if !strings.Contains(all, want) {
			t.Errorf("log lacks %q:\n%s", want, all)
		}
	}
	if strings.Contains(all, "m1/c1 unreachable") {
		t.Errorf("m1 logged as unreachable:\n%s", all)
	}
	// the next tick: m2 answers again
	logs = nil
	_, err = e.Tick(context.Background())
	must(t, err)
	if !strings.Contains(strings.Join(logs, "\n"), "m2/c1 reachable again") {
		t.Errorf("no recovery line: %v", logs)
	}
}

// cancelTr fails every probe the way a cut-off ssh does when the controller stops: the context is cancelled.
type cancelTr struct {
	fakeTr
	cancel context.CancelFunc
}

func (c *cancelTr) Run(ctx context.Context, m *Machine, s string) (string, error) {
	if strings.Contains(s, "free_mb=") {
		c.cancel()
		return "", context.Canceled
	}
	return c.fakeTr.Run(ctx, m, s)
}

// a probe cut off by the controller's own shutdown is not "unreachable": no state change, no log line, no retry
func TestProbeCancelledByShutdownIsNotUnreachable(t *testing.T) {
	cfg := testCfg(t)
	cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
	ctx, cancel := context.WithCancel(context.Background())
	tr := &cancelTr{cancel: cancel}
	e := newEngine(t, cfg, tr, "2026-12-08 14:00")
	var logs []string
	e.logf = func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }
	m := &e.cfg.Machines[0]
	ms := e.probe(ctx, m, &m.Clusters[0])
	if ms.State == StUnreachable || strings.Contains(ms.Reason, "unreachable") {
		t.Errorf("cancelled probe marked unreachable: %+v", ms)
	}
	if all := strings.Join(logs, "\n"); strings.Contains(all, "unreachable") || strings.Contains(all, "retrying") {
		t.Errorf("cancelled probe logged:\n%s", all)
	}
}
