package main

// Regression fixtures from the zoo (design §6.10, README「回归 fixture」): a per-run fixture of a scenario becomes a
// regression fixture labeled from the scenario catalog (the injected fault is known: label source zoo-scenario),
// with its own slice of the run's Prometheus TSDB (the 2h blocks around the incidents, ~50-150 MB) under
// <replay>/tsdb/regress/<id> — never pruned, unlike the per-run copies — so it stays replayable.
//
//   - by hand: -capture-regression <per-run fixture dir> [scenario…] -regression DIR -origin "…" (seeding);
//   - after every live run of the main set: the scenarios that were not fully right (at most maxPerScenario
//     regression fixtures per scenario, counting the ones already there).

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/regress"
)

// maxPerScenario: regression fixtures kept per zoo scenario (the nightly adds misses until a scenario has this many).
const maxPerScenario = 2

// slice window around the incidents: rule / AI queries look back up to ~2h (recent_change) and use [1h] ranges
const (
	sliceBefore = 3 * time.Hour
	sliceAfter  = 30 * time.Minute
)

var unsafeID = regexp.MustCompile(`[^a-z0-9._-]+`)

func regressionID(scenario, sourceRun string) string {
	return scenario + "--" + strings.Trim(unsafeID.ReplaceAllString(strings.ToLower(sourceRun), "-"), "-")
}

// expectOf: a scenario's declared expectation.
func expectOf(s *Scenario) *regress.Expect {
	return &regress.Expect{Category: s.Category, Accept: s.Accept, Workload: s.Target.Workload, Fix: s.Expect.Fix,
		Outcome: s.Expect.Outcome, Note: s.Expect.Note}
}

// captureFromFixtures: regression fixtures from the per-run fixtures in src (scenario ids filter; none = all
// non-control scenarios that have a TSDB). An existing regression fixture of the same id is kept.
func captureFromFixtures(ctx context.Context, src, regDir, replayDir string, catalog []*Scenario, ids []string, origin string) ([]string, error) {
	fs, err := loadFixtures(src)
	if err != nil {
		return nil, err
	}
	byID := map[string]*Scenario{}
	for _, s := range catalog {
		byID[s.ID] = s
	}
	want := map[string]bool{}
	for _, id := range ids {
		want[id] = true
	}
	var made []string
	for _, f := range fs {
		s := byID[f.Scenario]
		if f.Regression() || s == nil || s.Control || (len(ids) > 0 && !want[f.Scenario]) {
			continue
		}
		p, err := captureOne(ctx, f, s, regDir, replayDir, origin)
		if err != nil {
			return made, fmt.Errorf("%s: %w", f.Scenario, err)
		}
		if p != "" {
			made = append(made, p)
		}
	}
	return made, nil
}

func captureOne(ctx context.Context, f Fixture, s *Scenario, regDir, replayDir, origin string) (string, error) {
	id := regressionID(s.ID, f.SourceRun)
	p := filepath.Join(regDir, id+".json")
	if _, err := os.Stat(p); err == nil {
		log.Printf("regression %s: exists, kept", id)
		return "", nil
	}
	if len(f.Incidents) == 0 {
		return "", fmt.Errorf("no incidents")
	}
	g := f
	g.ID, g.DataClass, g.Instance, g.Made = id, regress.DataSynthetic, "zoo", time.Now().UTC()
	g.Expect = expectOf(s)
	g.Label = &regress.Label{Status: regress.StatusLabeled, Source: regress.SourceZoo, Scenario: s.ID, By: "zoo scenario catalog",
		At: time.Now().UTC(), Note: "故障动物园场景 " + filepath.Base(s.File) + " 的标准答案(注入的故障已知)"}
	g.Origin = origin
	g.TSDB = ""
	if f.TSDB != "" {
		from, to := f.Incidents[0].EvalAt, f.Incidents[0].EvalAt
		for _, in := range f.Incidents {
			for _, t := range []time.Time{in.EvalAt, in.Symptom.StartsAt} {
				if !t.IsZero() && t.Before(from) {
					from = t
				}
			}
			if in.EvalAt.After(to) {
				to = in.EvalAt
			}
		}
		rel := "regress/" + id
		dst := filepath.Join(replayDir, "tsdb", filepath.FromSlash(rel))
		note, err := sliceTSDB(ctx, tsdbDir(replayDir, f.TSDB), dst, from.Add(-sliceBefore), to.Add(sliceAfter), f)
		if err != nil {
			_ = os.RemoveAll(dst)
			return "", fmt.Errorf("tsdb slice: %w", err)
		}
		g.TSDB = rel
		g.Origin = strings.TrimSpace(g.Origin + "; " + note)
	}
	return regress.Write(regDir, g)
}

// sliceTSDB: the persisted blocks of src that overlap from..to (each a 2h block, copied as is: staleness markers
// and all), plus the head (wal, chunks_head) when the window reaches past the last block; then the same canary
// queries against the full copy and the slice at every incident's evaluation time must agree. (A promtool
// dump-openmetrics → create-blocks round trip was tried first: it drops staleness markers, and an alert that had
// just ended still counted in ALERTS — the canaries caught it.)
func sliceTSDB(ctx context.Context, src, dst string, from, to time.Time, f Fixture) (string, error) {
	if _, err := os.Stat(src); err != nil {
		return "", err
	}
	work, err := os.MkdirTemp(filepath.Dir(filepath.Dir(src)), "slice-") // next to tsdb/: same volume (clone copy)
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(work)
	cp := func(a, b string) error {
		if out, err := exec.CommandContext(ctx, "cp", "-cR", a, b).CombinedOutput(); err != nil {
			if out2, err2 := exec.CommandContext(ctx, "cp", "-R", a, b).CombinedOutput(); err2 != nil {
				return fmt.Errorf("copy %s: %v %s %s", a, err2, out, out2)
			}
		}
		return nil
	}
	clone := filepath.Join(work, "src")
	if err := cp(src, clone); err != nil {
		return "", err
	}
	cut := filepath.Join(work, "cut")
	if err := os.MkdirAll(cut, 0o755); err != nil {
		return "", err
	}
	metas, _ := filepath.Glob(filepath.Join(src, "*", "meta.json"))
	var last int64
	blocks := 0
	for _, m := range metas {
		b, err := os.ReadFile(m)
		if err != nil {
			return "", err
		}
		var meta struct {
			MinTime int64 `json:"minTime"`
			MaxTime int64 `json:"maxTime"`
		}
		if err := json.Unmarshal(b, &meta); err != nil {
			return "", err
		}
		last = max(last, meta.MaxTime)
		if meta.MaxTime < from.UnixMilli() || meta.MinTime > to.UnixMilli() {
			continue
		}
		if err := cp(filepath.Dir(m), filepath.Join(cut, filepath.Base(filepath.Dir(m)))); err != nil {
			return "", err
		}
		blocks++
	}
	head := ""
	if to.UnixMilli() > last {
		for _, d := range []string{"wal", "chunks_head"} {
			if _, err := os.Stat(filepath.Join(src, d)); err == nil {
				if err := cp(filepath.Join(src, d), filepath.Join(cut, d)); err != nil {
					return "", err
				}
			}
		}
		head = " + head"
	}
	if blocks == 0 && head == "" {
		return "", fmt.Errorf("no block of %s overlaps %s..%s", src, from.Format(time.RFC3339), to.Format(time.RFC3339))
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", err
	}
	if err := cp(cut, dst); err != nil {
		return "", err
	}
	// canaries: the full copy vs the slice
	full, stopFull, err := startProm(ctx, "remedy-slice-full", clone)
	if err != nil {
		return "", err
	}
	defer stopFull()
	sliceWork := filepath.Join(work, "slice")
	if out, err := exec.CommandContext(ctx, "cp", "-R", dst, sliceWork).CombinedOutput(); err != nil {
		return "", fmt.Errorf("copy slice: %v %s", err, out)
	}
	sl, stopSlice, err := startProm(ctx, "remedy-slice-cut", sliceWork)
	if err != nil {
		return "", err
	}
	defer stopSlice()
	n := 0
	for _, in := range f.Incidents {
		ns := in.Symptom.Target.Namespace
		for _, q := range []string{
			fmt.Sprintf(`sum(kube_pod_container_status_restarts_total{namespace=%q})`, ns),
			fmt.Sprintf(`count(ALERTS{namespace=%q,alertstate="firing"}) or vector(0)`, ns),
			fmt.Sprintf(`sum(rate(container_cpu_usage_seconds_total{namespace=%q,container!=""}[5m]))`, ns),
			fmt.Sprintf(`sum(increase(kube_pod_container_status_restarts_total{namespace=%q}[1h]))`, ns),
		} {
			a, err := promValue(full, q, in.EvalAt)
			if err != nil {
				return "", err
			}
			b, err := promValue(sl, q, in.EvalAt)
			if err != nil {
				return "", err
			}
			if math.Abs(a-b) > 1e-6*math.Max(1, math.Abs(a)) {
				return "", fmt.Errorf("slice differs at %s: %s = %g (full) vs %g (slice)", in.EvalAt.Format(time.RFC3339), q, a, b)
			}
			n++
		}
	}
	return fmt.Sprintf("TSDB 切片: %d 个 2h 块%s, 覆盖 %s–%s(%d 个对照查询和完整副本一致)", blocks, head, from.Format("01-02 15:04Z"), to.Format("15:04Z"), n), nil
}

// startProm: a throwaway Prometheus (the zoo's image) on a TSDB directory.
func startProm(ctx context.Context, name, dir string) (string, func(), error) {
	_ = exec.CommandContext(ctx, "docker", "rm", "-f", name).Run()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	args := append([]string{"run", "-d", "--rm", "--name", name, "-p", fmt.Sprintf("127.0.0.1:%d:9090", port)}, dockerUser()...)
	out, err := exec.CommandContext(ctx, "docker", append(args, "-v", dir+":/prometheus", promImage, "--storage.tsdb.path=/prometheus",
		"--storage.tsdb.retention.time=100y", "--config.file=/dev/null")...).CombinedOutput()
	if err != nil {
		return "", nil, fmt.Errorf("docker run prometheus: %v %s", err, out)
	}
	stop := func() { _ = exec.Command("docker", "rm", "-f", name).Run() }
	u := fmt.Sprintf("http://127.0.0.1:%d", port)
	for i := 0; i < 120; i++ {
		if resp, err := http.Get(u + "/-/ready"); err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return u, stop, nil
			}
		}
		time.Sleep(time.Second)
	}
	stop()
	return "", nil, fmt.Errorf("prometheus %s not ready", name)
}

// promValue: an instant query's value (the sum over series; 0 for an empty result).
func promValue(base, q string, at time.Time) (float64, error) {
	resp, err := http.Get(base + "/api/v1/query?query=" + url.QueryEscape(q) + "&time=" + strconv.FormatFloat(float64(at.UnixMilli())/1000, 'f', 3, 64))
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	var r struct {
		Status string `json:"status"`
		Data   struct {
			Result []struct {
				Value []any `json:"value"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return 0, err
	}
	if r.Status != "success" {
		return 0, fmt.Errorf("query %s: %s", q, r.Status)
	}
	v := 0.0
	for _, s := range r.Data.Result {
		if len(s.Value) == 2 {
			x, _ := strconv.ParseFloat(fmt.Sprint(s.Value[1]), 64)
			v += x
		}
	}
	return v, nil
}

// captureMisses: after a live run of the main set, its not-fully-right scenarios become regression fixtures (from
// the run's own fixtures), up to maxPerScenario per scenario.
func (r *runner) captureMisses(ctx context.Context, catalog []*Scenario) {
	if r.regression == "" || r.set != "main" {
		return
	}
	miss, err := failing(r.out)
	if err != nil {
		log.Printf("regression: %v", err)
		return
	}
	have := map[string]int{}
	existing, _ := regress.Load(r.regression)
	for _, f := range existing {
		if f.Label != nil && f.Label.Scenario != "" {
			have[f.Label.Scenario]++
		}
	}
	var ids []string
	for _, s := range catalog {
		if miss[s.ID] && !s.Control && have[s.ID] < maxPerScenario {
			ids = append(ids, s.ID)
		}
	}
	if len(ids) == 0 {
		log.Printf("regression: no new misses to capture")
		return
	}
	made, err := captureFromFixtures(ctx, filepath.Join(r.out, "fixtures"), r.regression, filepath.Join(r.work, "replay"), catalog, ids,
		"live 运行 "+filepath.Base(r.out)+" 没有完全对的场景(自动收集)")
	if err != nil {
		log.Printf("regression: %v", err)
	}
	log.Printf("regression: %d new fixtures in %s", len(made), r.regression)
}
