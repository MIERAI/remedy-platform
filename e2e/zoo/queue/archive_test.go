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
		"c001.log":                            "log",
		"c001/results.json":                   "{}",
		"c001/s1/incidents.json":              "[]",
		"c001/s1/clean.json":                  "[]",
		"c001/s1/state/ai-runs/sym-1.json":    `{"context_docs":[{"name":"alert"}]}`,
		"c001/s1/state/remedy.db":             "db",
		"c001/s1/state/remedy.db-wal":         "wal",
		"c001/s1/state/regression/inc-1.json": "{}",
		"c001/fixtures/s1.json":               "{}",
		"replay/x.tsdb":                       "t",
		"c001/s2/state/ai-runs/sym-2.json":    "{}",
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
	for _, want := range []string{"c001.log", "c001/results.json", "c001/s1/incidents.json", "c001/s1/clean.json", "c001/s1/state/ai-runs/sym-1.json", "c001/s2/state/ai-runs/sym-2.json"} {
		if _, err := os.Stat(filepath.Join(dst, want)); err != nil {
			t.Errorf("the archive lacks %s", want)
		}
	}
	for _, not := range []string{"c001/s1/state/remedy.db", "c001/s1/state/remedy.db-wal", "c001/s1/state/regression", "c001/fixtures", "replay/x.tsdb"} {
		if _, err := os.Stat(filepath.Join(dst, not)); err == nil {
			t.Errorf("the archive must not hold %s", not)
		}
	}
	if !strings.Contains(ArchiveScript(&Cluster{WorkDir: "~/w"}, "b"), "tar -czf -") {
		t.Error("script shape")
	}
}
