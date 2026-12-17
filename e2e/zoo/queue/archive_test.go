package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The archive keeps the AI run records and drops the bulky parts; checked with a real tar of a real tree.
func TestArchiveKeepsAIRunsAndDropsBulk(t *testing.T) {
	if _, err := exec.LookPath("tar"); err != nil {
		t.Skip("no tar")
	}
	work := t.TempDir()
	b := filepath.Join(work, "queue", "b1")
	files := map[string]string{
		"c001.log":                                  "log",
		"c001/results.json":                         "{}",
		"c001/s1/incidents.json":                    "[]",
		"c001/s1/clean.json":                        "[]",
		"c001/s1/state/ai-runs/sym-1.json":          `{"context_docs":[{"name":"alert"}]}`,
		"c001/s1/state/remedy.db":                   "db",
		"c001/s1/state/remedy.db-wal":               "wal",
		"c001/s1/state/regression/inc-1.json":       "{}",
		"c001/fixtures/s1.json":                     "{}",
		"c001/fixtures/s1.trace.json":               "{}",
		"c001/fixtures/2026-12-17-0320.tsdb.tar.xz": "pack",
		"replay/x.tsdb":                             "t",
		"c001/s2/state/ai-runs/sym-2.json":          "{}",
	}
	for p, c := range files {
		must(t, os.MkdirAll(filepath.Dir(filepath.Join(b, p)), 0o755))
		must(t, os.WriteFile(filepath.Join(b, p), []byte(c), 0o644))
	}
	script := "x() { echo \"$1\"; }\n" + ArchiveScript(&Cluster{WorkDir: work}, "b1")
	out, err := exec.Command("bash", "-c", script).Output()
	if err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	must(t, ExtractArchive(string(out), dst))
	for _, want := range []string{"c001.log", "c001/results.json", "c001/s1/incidents.json", "c001/s1/clean.json", "c001/s1/state/ai-runs/sym-1.json", "c001/s2/state/ai-runs/sym-2.json",
		"c001/fixtures/s1.json", "c001/fixtures/s1.trace.json"} {
		if _, err := os.Stat(filepath.Join(dst, want)); err != nil {
			t.Errorf("the archive lacks %s", want)
		}
	}
	for _, not := range []string{"c001/s1/state/remedy.db", "c001/s1/state/remedy.db-wal", "c001/s1/state/regression", "c001/fixtures/2026-12-17-0320.tsdb.tar.xz", "replay/x.tsdb"} {
		if _, err := os.Stat(filepath.Join(dst, not)); err == nil {
			t.Errorf("the archive must not hold %s", not)
		}
	}
	if !strings.Contains(ArchiveScript(&Cluster{WorkDir: "~/w"}, "b"), "tar -czf -") {
		t.Error("script shape")
	}
}

// batch.sh clean_env: a task starts from the cluster's own settings, not from what the previous (maybe killed) task left.
func TestBatchCleanEnvKeepsOnlyTheClusterSettings(t *testing.T) {
	b, err := os.ReadFile("scripts/batch.sh")
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	i, j := strings.Index(s, "# >>> clean_env"), strings.Index(s, "# <<< clean_env")
	if i < 0 || j < i {
		t.Fatal("clean_env markers missing in batch.sh")
	}
	dir := t.TempDir()
	in := filepath.Join(dir, "zoo.env")
	must(t, os.WriteFile(in, []byte("ZOO_CLUSTER=remedy-zoo-w2\nZOO_API_PORT=16561\nZOO_PROM_PORT=19201\nZOO_MEMORY=4g\nZOO_OBSERVE=10m\nZOO_MODEL_BACKEND=openai\nZOO_MODEL=m\n"+
		"OPENAI_URL=https://x\nZOO_DB_OBSERVE=off\nZOO_RESET_SKIP=on\nZOO_KUBE_OBJECTS=on\nZOO_AI_CHALLENGE=revise\nNIGHTLY_GIT_NAME=n\n# a comment\n"), 0o644))
	out, err := exec.Command("sh", "-c", s[i:j]+"\nclean_env "+in).Output()
	if err != nil {
		t.Fatal(err)
	}
	got := string(out)
	for _, keep := range []string{"ZOO_CLUSTER=remedy-zoo-w2", "ZOO_API_PORT=16561", "ZOO_PROM_PORT=19201", "ZOO_MEMORY=4g", "ZOO_MODEL_BACKEND=openai", "OPENAI_URL=https://x", "NIGHTLY_GIT_NAME=n", "# a comment"} {
		if !strings.Contains(got, keep) {
			t.Errorf("must keep %q:\n%s", keep, got)
		}
	}
	for _, drop := range []string{"ZOO_OBSERVE", "ZOO_DB_OBSERVE", "ZOO_RESET_SKIP", "ZOO_KUBE_OBJECTS", "ZOO_AI_CHALLENGE"} {
		if strings.Contains(got, drop) {
			t.Errorf("a leftover switch %q must be dropped:\n%s", drop, got)
		}
	}
}
