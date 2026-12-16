package main

// remedy replay --live-model: the recorded incidents re-diagnosed with the configured model answering (prompts rebuilt
// by today's code from the recorded evidence; internal/server/replay_live.go). One JSON line per attempt, a summary
// line on stderr. Scoring against an answer key happens outside.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/MIERAI/remedy-platform/internal/server"
	"github.com/MIERAI/remedy-platform/internal/trace"
)

type liveOptions struct {
	on                              bool
	trace, config, scenario, corpus string
	modelConfig, out                string
	concurrency                     int
	timeout                         time.Duration
}

// liveJob: one attempt with the configuration it replays under (cfgErr: the scenario could not be loaded).
type liveJob struct {
	scenario string
	cfg      *server.Config
	attempt  trace.Attempt
	cfgErr   error
}

func runReplayLive(ctx context.Context, stdout, stderr io.Writer, o liveOptions) error {
	if (o.trace == "") == (o.corpus == "") {
		return errors.New(replayUsage)
	}
	var mo *server.ModelOverride
	if o.modelConfig != "" {
		var err error
		if mo, err = server.LoadModelOverride(o.modelConfig); err != nil {
			return err
		}
	}
	var jobs []liveJob
	if o.corpus != "" {
		dirs, err := os.ReadDir(o.corpus)
		if err != nil {
			return err
		}
		for _, d := range dirs {
			if !d.IsDir() {
				continue
			}
			v := filepath.Join(o.corpus, d.Name())
			tr := filepath.Join(v, "traces")
			if _, err := os.Stat(tr); err != nil {
				tr = filepath.Join(v, "state", "traces")
			}
			if _, err := os.Stat(tr); err != nil {
				continue // a scenario without traces: nothing to replay
			}
			jobs = append(jobs, scenarioJobs(d.Name(), tr, filepath.Join(v, "remedy.yaml"), mo)...)
		}
	} else {
		jobs = scenarioJobs(o.scenario, o.trace, o.config, mo)
	}
	if len(jobs) == 0 {
		return errors.New("replay --live-model: no recorded attempts found")
	}

	w := stdout
	if o.out != "" {
		f, err := os.Create(o.out)
		if err != nil {
			return err
		}
		defer f.Close()
		w = f
	}
	n := max(o.concurrency, 1)
	results := make([]server.LiveResult, len(jobs))
	done := make([]bool, len(jobs))
	var mu sync.Mutex
	next := 0 // lines are written in job order as soon as the earlier ones are done
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	var writeErr error
	sem := make(chan struct{}, n)
	var wg sync.WaitGroup
	t0 := time.Now()
	for i, j := range jobs {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			var r server.LiveResult
			if j.cfgErr != nil {
				r = server.LiveResult{Incident: j.attempt.Incident, Attempt: j.attempt.N, Error: j.cfgErr.Error()}
			} else {
				r = server.ReplayLive(ctx, j.cfg, j.attempt, o.timeout)
			}
			r.Scenario = j.scenario
			mu.Lock()
			defer mu.Unlock()
			results[i], done[i] = r, true
			for next < len(jobs) && done[next] {
				if err := enc.Encode(results[next]); err != nil && writeErr == nil {
					writeErr = err
				}
				next++
			}
		}()
	}
	wg.Wait()
	if writeErr != nil {
		return writeErr
	}
	fmt.Fprintln(stderr, liveSummary(results, time.Since(t0)))
	return nil
}

// scenarioJobs: the attempts of one trace file / directory under its configuration (an unloadable configuration or
// trace gives one error job, so the other scenarios still run).
func scenarioJobs(scenario, tracePath, cfgPath string, mo *server.ModelOverride) []liveJob {
	c, err := server.LoadConfig(cfgPath)
	if err == nil {
		mo.Apply(c)
	}
	attempts, terr := trace.Load(tracePath)
	if terr != nil {
		return []liveJob{{scenario: scenario, cfgErr: terr, attempt: trace.Attempt{Incident: tracePath}}}
	}
	sort.SliceStable(attempts, func(a, b int) bool { return attempts[a].Incident < attempts[b].Incident })
	out := make([]liveJob, 0, len(attempts))
	for _, a := range attempts {
		out = append(out, liveJob{scenario: scenario, cfg: c, attempt: a, cfgErr: err})
	}
	return out
}

func liveSummary(rs []server.LiveResult, took time.Duration) string {
	changed, same, errs, calls, in, outTok := 0, 0, 0, 0, 0, 0
	for _, r := range rs {
		switch {
		case r.Error != "":
			errs++
		case r.Changed:
			changed++
		default:
			same++
		}
		calls += r.ModelCalls
		in += r.TokensIn
		outTok += r.TokensOut
	}
	return fmt.Sprintf("live replay: %d attempts: changed %d, same %d, errors %d; model calls %d, tokens in %d out %d; %s",
		len(rs), changed, same, errs, calls, in, outTok, took.Round(time.Second))
}
