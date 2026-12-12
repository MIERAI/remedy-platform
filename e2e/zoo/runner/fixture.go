package main

// Replay fixtures (README「回放」): what one live scenario left behind, enough to re-run only the part after the
// alert — context → diagnosis (rules + AI) → proposal → gate / fixer-plugin checks → the incident's final state —
// without the cluster. One file per scenario: zoo-replay/v1.
//
//	symptom        the incident's symptom as the platform had it after the context providers (alert labels, the
//	               alert rule, recent_change), Target.Repo cleared (the replay sets its own gitops repo)
//	eval_at        when the live pass diagnosed it: rule queries without a time are evaluated then
//	prometheus     a TSDB copy of the zoo's Prometheus that covers the incident (replay serves every query from it,
//	               so the model may ask anything) — or nothing, and then only `recorded` answers (partial)
//	recorded       every query result the live diagnosis kept (claims), by expression
//	gitops         the zoo gitops repo's storefront/ tree at the scenario's commit (tag baseline + the scenario's
//	               git steps), and the rendered (kustomize build) workloads of it
//	live           what the live run concluded (for comparison only)

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/regress"
)

const fixtureSchema = regress.Schema

// The fixture types live in internal/regress (the platform writes regression fixtures of the same format).
type (
	Fixture         = regress.Fixture
	FixtureIncident = regress.Incident
	FixtureLive     = regress.Live
)

// firstWave: the incidents the fault itself caused — the first one and those opened within 5 minutes of it (later
// ones are often consequences of remedy's own merged fixes) — at most max, the scenario's target workload first.
func firstWave(s *Scenario, incs []port.Incident, max int) []port.Incident {
	if len(incs) == 0 {
		return nil
	}
	first := incs[0].CreatedAt
	for _, i := range incs {
		if i.CreatedAt.Before(first) {
			first = i.CreatedAt
		}
	}
	var w []port.Incident
	for _, i := range incs {
		if i.CreatedAt.Sub(first) <= 5*time.Minute {
			w = append(w, i)
		}
	}
	sort.SliceStable(w, func(a, b int) bool {
		ta, tb := w[a].Symptom.Target.Name == s.Target.Workload, w[b].Symptom.Target.Name == s.Target.Workload
		if ta != tb {
			return ta
		}
		return w[a].CreatedAt.Before(w[b].CreatedAt)
	})
	if len(w) > max {
		w = w[:max]
	}
	return w
}

// gitopsTree: storefront/ of the zoo gitops repo at tag baseline, with the scenario's git steps applied (what the
// gitops repo looked like while the fault was live). Deterministic: the same baseline and scenario give the same tree.
func gitopsTree(ctx context.Context, gitops string, s *Scenario, tag string, l lane) (map[string]string, error) {
	out, err := gitOut(ctx, gitops, "ls-tree", "-r", "--name-only", "baseline", "--", "storefront")
	if err != nil {
		return nil, err
	}
	tree := map[string]string{}
	for _, f := range strings.Fields(out) {
		b, err := exec.CommandContext(ctx, "git", "-C", gitops, "show", "baseline:"+f).Output()
		if err != nil {
			return nil, fmt.Errorf("git show %s: %w", f, err)
		}
		tree[f] = string(b)
	}
	sub := strings.NewReplacer("@TAG@", tag, "@NS@", l.ns())
	for _, st := range s.Inject.Steps {
		if st.Git == nil {
			continue
		}
		file := l.file(st.Git.File)
		text, ok := tree[file]
		if !ok {
			return nil, fmt.Errorf("git step: no %s at baseline", file)
		}
		for _, rp := range st.Git.Replace {
			old := sub.Replace(rp.Old)
			if strings.Count(text, old) != 1 {
				return nil, fmt.Errorf("git step: %q occurs %d times in %s", old, strings.Count(text, old), file)
			}
			text = strings.Replace(text, old, sub.Replace(rp.New), 1)
		}
		tree[file] = text
	}
	return tree, nil
}

// laneOf: the lane whose namespace is ns (lane zoo when none is).
func laneOf(ns string) lane {
	for _, l := range lanes {
		if l.ns() == ns {
			return l
		}
	}
	return lanes[0]
}

// fixtureLane: the lane a fixture's scenario ran in (its first incident's namespace, as makeFixtures chose it).
func fixtureLane(f Fixture) lane {
	if len(f.Incidents) == 0 {
		return lanes[0]
	}
	return laneOf(f.Incidents[0].Symptom.Target.Namespace)
}

// writeTree writes a path → content map under dir.
func writeTree(dir string, tree map[string]string) error {
	for p, c := range tree {
		f := filepath.Join(dir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(f, []byte(c), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// renderWorkloads: `kubectl kustomize storefront/overlays/<lane>` of the tree, one manifest per workload (Deployment /
// StatefulSet / CronJob) by name.
func renderWorkloads(ctx context.Context, tree map[string]string, l lane) (map[string]string, error) {
	dir, err := os.MkdirTemp("", "zoo-render-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	if err := writeTree(dir, tree); err != nil {
		return nil, err
	}
	out, err := exec.CommandContext(ctx, "kubectl", "kustomize", filepath.Join(dir, "storefront", "overlays", l.env)).Output()
	if err != nil {
		return nil, fmt.Errorf("kubectl kustomize: %w", err)
	}
	res := map[string]string{}
	for _, doc := range strings.Split(string(out), "\n---\n") {
		var m struct {
			Kind     string `yaml:"kind"`
			Metadata struct {
				Name string `yaml:"name"`
			} `yaml:"metadata"`
		}
		if yaml.Unmarshal([]byte(doc), &m) != nil {
			continue
		}
		switch m.Kind {
		case "Deployment", "StatefulSet", "DaemonSet", "CronJob", "Rollout":
			res[m.Metadata.Name] = strings.TrimSpace(doc) + "\n"
		}
	}
	return res, nil
}

func recordedOf(d *contract.Diagnosis) map[string]contract.Recorded { return regress.RecordedOf(d) }

// copyMetaFile: written by recordFixtures into a TSDB copy — what the copy holds beyond its compacted blocks.
const copyMetaFile = "remedy-copy.json"

// copyMeta: HeadMinTimeMs is the oldest sample of the Prometheus head (in the copy's WAL) when the copy was made,
// unix ms (data.headStats.minTime of /api/v1/status/tsdb). A young Prometheus (< ~2-3 h, or just restarted) has
// all its samples in the head and no block yet.
type copyMeta struct {
	HeadMinTimeMs int64 `json:"head_min_time_ms"`
}

// writeCopyMeta records the head's oldest sample time into the copy directory.
func writeCopyMeta(dir string, headMinMs int64) error {
	b, err := json.Marshal(copyMeta{HeadMinTimeMs: headMinMs})
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, copyMetaFile), append(b, '\n'), 0o644)
}

// headCovers: the copy's recorded head holds samples from at or before t.
func headCovers(dir string, t time.Time) bool {
	b, err := os.ReadFile(filepath.Join(dir, copyMetaFile))
	if err != nil {
		return false
	}
	var m copyMeta
	return json.Unmarshal(b, &m) == nil && m.HeadMinTimeMs > 0 && !time.UnixMilli(m.HeadMinTimeMs).After(t)
}

// tsdbCovers: the TSDB copy holds samples from before t — its oldest block starts at or before t, or (no such
// block) the head recorded at copy time does.
func tsdbCovers(dir string, t time.Time) bool {
	if headCovers(dir, t) {
		return true
	}
	ms, _ := filepath.Glob(filepath.Join(dir, "*", "meta.json"))
	for _, m := range ms {
		b, err := os.ReadFile(m)
		if err != nil {
			continue
		}
		var meta struct {
			MinTime int64 `json:"minTime"`
		}
		if json.Unmarshal(b, &meta) == nil && meta.MinTime > 0 && !time.UnixMilli(meta.MinTime).After(t) {
			return true
		}
	}
	return false
}

// makeFixtures: one fixture per (non-control) scenario of a live run directory, into outDir. tsdbID names the TSDB copy
// under replayDir/tsdb that covers the run ("" = none).
func makeFixtures(ctx context.Context, runDir, outDir, gitops, replayDir, tsdbID string, catalog []*Scenario, maxPer int) ([]string, error) {
	b, err := os.ReadFile(filepath.Join(runDir, "results.json"))
	if err != nil {
		return nil, err
	}
	var run Run
	if err := json.Unmarshal(b, &run); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return nil, err
	}
	src := filepath.Base(runDir)
	if p := filepath.Base(filepath.Dir(runDir)); p != "zoo" {
		src = p + "/" + src
	}
	var made []string
	for _, s := range catalog {
		if s.Control {
			continue
		}
		var incs []port.Incident
		ib, err := os.ReadFile(filepath.Join(runDir, s.ID, "incidents.json"))
		if err != nil {
			continue // not run
		}
		if err := json.Unmarshal(ib, &incs); err != nil || len(incs) == 0 {
			continue
		}
		l := laneOf(incs[0].Symptom.Target.Namespace) // the lane the scenario ran in
		tree, err := gitopsTree(ctx, gitops, s, run.Tag, l)
		if err != nil {
			return made, fmt.Errorf("%s: %w", s.ID, err)
		}
		rendered, err := renderWorkloads(ctx, tree, l)
		if err != nil {
			return made, fmt.Errorf("%s: %w", s.ID, err)
		}
		f := Fixture{Schema: fixtureSchema, Scenario: s.ID, SourceRun: src, Remedy: run.Remedy, Storefront: run.Tag,
			Made: time.Now().UTC(), Gitops: tree, Rendered: rendered}
		covered := tsdbID != ""
		for _, inc := range firstWave(s, incs, maxPer) {
			sy := inc.Symptom
			sy.Target.Repo = ""
			fi := FixtureIncident{ID: inc.ID, Symptom: sy, EvalAt: inc.CreatedAt, Recorded: recordedOf(inc.Diagnosis)}
			if d := inc.Diagnosis; d != nil && !d.At.IsZero() {
				fi.EvalAt = d.At.UTC()
			}
			ir := incidentResult(s, inc, nil, inc.CreatedAt)
			fi.Live = &FixtureLive{State: inc.State, By: ir.By, Category: ir.Category, Layer: ir.Layer, Fix: ir.Fix, Mitigation: ir.Mitigation, Reason: truncate(ir.Reason, 300)}
			if covered && !tsdbCovers(filepath.Join(replayDir, "tsdb", tsdbID), sy.StartsAt) {
				covered = false
			}
			f.Incidents = append(f.Incidents, fi)
		}
		if covered {
			f.TSDB = tsdbID
		}
		p := filepath.Join(outDir, s.ID+".json")
		if err := writeJSON(p, f); err != nil {
			return made, err
		}
		if sd := filepath.Join(runDir, s.ID, "snapshot"); dirExists(sd) { // the evidence sources frozen at the first alert (snapshot.go)
			dst := filepath.Join(outDir, s.ID+".snapshot")
			_ = os.RemoveAll(dst)
			if out, err := exec.Command("cp", "-R", sd, dst).CombinedOutput(); err != nil {
				return made, fmt.Errorf("%s: snapshot: %v %s", s.ID, err, out)
			}
			if _, err := verifySnapshot(dst); err != nil { // the copy must be the same snapshot
				return made, fmt.Errorf("%s: snapshot copy: %w", s.ID, err)
			}
		}
		if tr := observedTrace(filepath.Join(runDir, s.ID), s.ID, src); tr != nil { // what the live diagnosis actually read (trace.go)
			if err := writeJSON(filepath.Join(outDir, s.ID+".trace.json"), tr); err != nil {
				return made, err
			}
		}
		made = append(made, p)
	}
	return made, nil
}

func loadFixtures(dir string) ([]Fixture, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	var out []Fixture
	for _, p := range files {
		b, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		var f Fixture
		if err := json.Unmarshal(b, &f); err != nil {
			return nil, fmt.Errorf("%s: %w", p, err)
		}
		if f.Schema != fixtureSchema {
			continue
		}
		out = append(out, f)
	}
	return out, nil
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
