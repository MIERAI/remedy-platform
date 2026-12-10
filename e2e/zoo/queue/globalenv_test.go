package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func envLines(t *testing.T, p Plan) []string {
	t.Helper()
	e, err := p.BatchEnv()
	if err != nil {
		t.Fatal(err)
	}
	if e["ZQ_ENV_LINES"] == "" {
		return nil
	}
	return strings.Split(e["ZQ_ENV_LINES"], "\n")
}

// The config's env goes to every batch; a job's own value wins key by key; no env anywhere changes nothing.
func TestGlobalEnvUnderTheJobEnv(t *testing.T) {
	cfg := testCfg(t)
	m, cl := &cfg.Machines[0], &cfg.Machines[0].Clusters[0]
	base := Plan{Machine: m, Cluster: cl, Batch: "b", IDs: []string{"a1"}, Lanes: 1}

	p := base
	p.Job = job("j", "main", nil)
	if got := envLines(t, p); got != nil {
		t.Errorf("no env anywhere: %v", got)
	}

	p.GlobalEnv = map[string]string{"ZOO_RESET_SKIP": "on", "ZOO_B": "1"}
	if got := strings.Join(envLines(t, p), ","); got != "ZOO_B=1,ZOO_RESET_SKIP=on" {
		t.Errorf("global env only: %s", got)
	}

	p.Job = job("j", "main", func(j *Job) { j.Env = map[string]string{"ZOO_RESET_SKIP": "off", "ZOO_C": "x"} })
	if got := strings.Join(envLines(t, p), ","); got != "ZOO_B=1,ZOO_C=x,ZOO_RESET_SKIP=off" {
		t.Errorf("the job's own value must win: %s", got)
	}
	e, _ := p.BatchEnv()
	if e["ZQ_ENV_KEYS"] != "ZOO_B|ZOO_C|ZOO_RESET_SKIP" {
		t.Errorf("keys %q (batch.sh strips these keys from the old zoo.env before adding the new lines)", e["ZQ_ENV_KEYS"])
	}

	p.GlobalEnv = map[string]string{"bad key": "1"}
	if _, err := p.BatchEnv(); err == nil {
		t.Error("a bad global key must be refused")
	}
}

func TestConfigEnvValidated(t *testing.T) {
	dir := t.TempDir()
	write := func(env string) string {
		p := filepath.Join(dir, "q.yaml")
		must(t, os.WriteFile(p, []byte("env:\n"+env+"machines:\n - {label: m, repo: ~/r, clusters: [{name: c, work_dir: ~/w, lanes: 1, nomodel_config: ~/n}]}\n"), 0o644))
		return p
	}
	c, err := LoadConfig(write("  ZOO_RESET_SKIP: \"on\"\n"))
	if err != nil || c.Env["ZOO_RESET_SKIP"] != "on" {
		t.Fatalf("good env: %+v %v", c, err)
	}
	if _, err := LoadConfig(write("  lower_case: \"x\"\n")); err == nil {
		t.Error("a lower case key must be refused at load")
	}
	if _, err := LoadConfig(write("  ZOO_X: \"a\\nb\"\n")); err == nil {
		t.Error("a line break in a value must be refused at load")
	}
}

// the engine hands the config's env to the plan of every batch it starts
func TestEngineStartsBatchesWithTheGlobalEnv(t *testing.T) {
	cfg := testCfg(t)
	cfg.Env = map[string]string{"ZOO_RESET_SKIP": "on"}
	cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
	must(t, os.WriteFile(cfg.JobsFile, []byte("jobs:\n - {id: j, set: main, arm: none, ids: [a1]}\n"), 0o644))
	tr := &fakeTr{}
	e := newEngine(t, cfg, tr, "2026-12-08 23:00")
	_, _ = e.Tick(nil)
	found := false
	for _, s := range tr.scripts {
		if strings.Contains(s, "ZQ_ENV_LINES='ZOO_RESET_SKIP=on'") {
			found = true
		}
	}
	if !found {
		t.Error("the batch's launch script lacks the global env")
	}
}
