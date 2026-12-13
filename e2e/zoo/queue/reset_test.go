package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResetScript(t *testing.T) {
	m := &Machine{Label: "m1", Repo: "~/my repo's"}
	cl := &Cluster{Name: "c1", WorkDir: "~/w 1"}
	s := ResetScript(m, cl, "")
	for _, want := range []string{
		`W="$(x '~/w 1')"`,          // the work dir, quoted and ~ expanded by the machine
		`R="$(x '~/my repo'\''s')"`, // a quote in the path survives
		"setsid -f bash -c",         // detached the way a batch is: nohup alone dies with the wsl.exe session
		"nohup bash -c",             // the fallback where there is no setsid (macOS)
		"./e2e/zoo/zoo.sh start",    // the reset itself: start the cluster if needed, reset every lane
		`REMEDY_ZOO_DIR="$2"`,       // this cluster's work dir
		"$W/queue/reset-",           // the log next to the batches
		"< /dev/null &",             // does not hold the ssh session
		`echo "reset started: $L"`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("script lacks %q:\n%s", want, s)
		}
	}
}

// reset: rebuild runs zoo.sh rebuild (no lanes named: the ones the cluster had, then the reset); anything else is start.
func TestResetScriptRebuild(t *testing.T) {
	m := &Machine{Label: "m1", Repo: "r"}
	cl := &Cluster{Name: "c1", WorkDir: "w"}
	if s := ResetScript(m, cl, ResetRebuild); !strings.Contains(s, `./e2e/zoo/zoo.sh rebuild'`) || strings.Contains(s, "zoo.sh start") {
		t.Errorf("rebuild script:\n%s", s)
	}
	for _, mode := range []string{"", ResetStart, "bogus"} {
		if s := ResetScript(m, cl, mode); !strings.Contains(s, `./e2e/zoo/zoo.sh start'`) {
			t.Errorf("mode %q: not zoo.sh start:\n%s", mode, s)
		}
	}
}

// cancel: the killed batch's cluster is reset at once, once per killed batch; a reset that cannot be started does not
// stop the cancel from being recorded.
func TestCancelResetsTheCluster(t *testing.T) {
	cfg := testCfg(t)
	cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
	must(t, os.WriteFile(cfg.JobsFile, []byte("jobs:\n - {id: j, set: main, arm: none, ids: [a1, a2]}\n"), 0o644))
	tr := &fakeTr{}
	e := newEngine(t, cfg, tr, "2026-12-08 23:00")
	_, _ = e.Tick(context.Background())
	tk := e.ownTask("m1", "c1")
	if tk == nil {
		t.Fatal("not started")
	}
	must(t, RequestCancel(cfg.StateDir, "j"))
	tr.collect = map[string]string{tk.Batch: collectOut}
	_, _ = e.Tick(context.Background())
	resets := 0
	for _, s := range tr.scripts {
		if strings.Contains(s, "zoo.sh start") && strings.Contains(s, "~/w1") {
			resets++
		}
	}
	if resets != 1 {
		t.Errorf("want one reset of m1/c1 after the cancel, got %d", resets)
	}
	if got := e.st.JobStatus("j"); got != "cancelled" {
		t.Errorf("status %s", got)
	}
}

type failingResetTr struct{ fakeTr }

func (f *failingResetTr) Run(ctx context.Context, m *Machine, s string) (string, error) {
	if strings.Contains(s, "zoo.sh start") {
		return "", errors.New("ssh: connection refused")
	}
	return f.fakeTr.Run(ctx, m, s)
}

func TestCancelStillRecordedWhenTheResetCannotStart(t *testing.T) {
	cfg := testCfg(t)
	cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
	must(t, os.WriteFile(cfg.JobsFile, []byte("jobs:\n - {id: j, set: main, arm: none, ids: [a1, a2]}\n"), 0o644))
	tr := &failingResetTr{}
	e := newEngine(t, cfg, tr, "2026-12-08 23:00")
	_, _ = e.Tick(context.Background())
	tk := e.ownTask("m1", "c1")
	must(t, RequestCancel(cfg.StateDir, "j"))
	tr.collect = map[string]string{tk.Batch: collectOut}
	_, _ = e.Tick(context.Background())
	if got := e.st.JobStatus("j"); got != "cancelled" {
		t.Errorf("a failing reset must not undo the cancel: status %s", got)
	}
}

func TestResetTargets(t *testing.T) {
	cfg := testCfg(t)
	all, err := cfg.ResetTargets("all")
	if err != nil || len(all) != 2 {
		t.Fatalf("all: %d %v", len(all), err)
	}
	one, err := cfg.ResetTargets("m2/c1")
	if err != nil || len(one) != 1 || one[0].M.Label != "m2" {
		t.Fatalf("one: %+v %v", one, err)
	}
	if _, err := cfg.ResetTargets("m9/c1"); err == nil {
		t.Error("an unknown cluster must be an error")
	}
	if _, err := cfg.ResetTargets("c1"); err == nil {
		t.Error("a bare cluster name without the machine must be an error")
	}
}

// config reset: start by default, rebuild when asked, anything else refused.
func TestConfigResetMode(t *testing.T) {
	dir := t.TempDir()
	base := "machines:\n - {label: m1, repo: r, clusters: [{name: c1, work_dir: w}]}\n"
	p := filepath.Join(dir, "q.yaml")
	for in, want := range map[string]string{"": ResetStart, "reset: start\n": ResetStart, "reset: rebuild\n": ResetRebuild} {
		must(t, os.WriteFile(p, []byte(base+in), 0o644))
		c, err := LoadConfig(p)
		if err != nil || c.Reset != want {
			t.Errorf("%q: %v %q, want %q", in, err, c.Reset, want)
		}
	}
	must(t, os.WriteFile(p, []byte(base+"reset: recreate\n"), 0o644))
	if _, err := LoadConfig(p); err == nil {
		t.Error("reset: recreate accepted")
	}
}
