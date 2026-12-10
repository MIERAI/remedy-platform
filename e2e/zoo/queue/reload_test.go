package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The controller picks up sets added to the config file while it runs; an invalid edit and changes to anything but
// the sets are logged and not applied.
func TestConfigReloadSetsOnly(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "sc")
	must(t, os.MkdirAll(root, 0o755))
	must(t, os.WriteFile(filepath.Join(root, "a1.yaml"), []byte("id: a1\ncategory: ca\n"), 0o644))
	extra := filepath.Join(dir, "private-extra")
	must(t, os.MkdirAll(extra, 0o755))
	must(t, os.WriteFile(filepath.Join(extra, "x1.yaml"), []byte("id: x1\ncategory: cx\n"), 0o644))
	jobs := filepath.Join(dir, "jobs.yaml")
	must(t, os.WriteFile(jobs, []byte("jobs:\n - {id: j, set: extra, arm: none}\n"), 0o644))

	p := filepath.Join(dir, "q.yaml")
	machines := "machines:\n - {label: m1, repo: ~/r, clusters: [{name: c1, work_dir: ~/w1}]}\n"
	base := fmt.Sprintf("scenarios_root: %s\njobs_file: %s\n", root, jobs)
	mod := time.Now().Add(-time.Hour)
	write := func(body string) { // a distinct mtime per edit, whatever the file system's granularity
		t.Helper()
		must(t, os.WriteFile(p, []byte(body), 0o644))
		mod = mod.Add(time.Minute)
		must(t, os.Chtimes(p, mod, mod))
	}
	write(base + machines)
	cfg, err := LoadConfig(p)
	if err != nil {
		t.Skip(err) // no tz database
	}
	e := newEngine(t, cfg, &fakeTr{}, "2026-12-09 14:00")
	var logs []string
	e.logf = func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }
	e.watchConfig(p)
	tick := func() {
		t.Helper()
		if _, err := e.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	count := func(sub string) int {
		n := 0
		for _, l := range logs {
			if strings.Contains(l, sub) {
				n++
			}
		}
		return n
	}

	tick()
	if r := e.st.Jobs["j"].Refuse; !strings.Contains(r, "no scenarios") {
		t.Fatalf("set extra is not in the config yet, the job must be refused: %q", r)
	}

	// the set is added after the engine was created: the next tick plans the job
	write(base + "sets:\n  extra: {src: " + extra + "}\n" + machines)
	tick()
	if js := e.st.Jobs["j"]; js.Refuse != "" || len(js.Tasks) == 0 || js.Tasks[0].Order[0] != "x1" {
		t.Fatalf("job must be runnable after the reload: refuse %q tasks %d (logs %q)", js.Refuse, len(js.Tasks), logs)
	}
	if e.cfg.SetSrc("extra") != extra || count("sets reloaded") != 1 {
		t.Errorf("sets not reloaded: %q %q", e.cfg.SetSrc("extra"), logs)
	}

	// an invalid edit is logged once per mtime and the sets in use are kept
	write("sets: [broken\n")
	tick()
	tick()
	if n := count("not valid"); n != 1 {
		t.Errorf("invalid config logged %d times: %q", n, logs)
	}
	if _, ok := e.cfg.Sets["extra"]; !ok || e.st.Jobs["j"].Refuse != "" {
		t.Error("an invalid config must not drop the sets in use")
	}
	write(base + "sets:\n  extra: {src: " + extra + "}\n") // no machines: fails Validate
	tick()
	if n := count("not valid"); n != 2 || len(e.cfg.Machines) != 1 {
		t.Errorf("config failing validation: %q", logs)
	}

	// a machine change is not applied, only reported; the sets of the same edit are
	write(base + "poll_seconds: 5\nsets:\n  extra: {src: " + extra + "}\n  more: {src: " + extra + "}\n" + machines +
		" - {label: m2, repo: ~/r, clusters: [{name: c1, work_dir: ~/w2}]}\n")
	tick()
	if len(e.cfg.Machines) != 1 || e.cfg.Machine("m2") != nil || e.cfg.PollSeconds != 60 {
		t.Errorf("machines/poll must stay as at start: %+v %d", e.cfg.Machines, e.cfg.PollSeconds)
	}
	if count("restart the controller") != 1 {
		t.Errorf("a non-set change must be logged: %q", logs)
	}
	if _, ok := e.cfg.Sets["more"]; !ok {
		t.Error("sets of an edit that also touches machines are still reloaded")
	}
}
