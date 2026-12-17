package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// A batch's TSDB pack comes to the controller streamed, next to the archive (which holds the fixtures but not the
// pack), and is removed from the machine once copied in full. Run with the real shell transport on this machine.
func TestFetchArchiveStreamsTSDBPack(t *testing.T) {
	if _, err := exec.LookPath("tar"); err != nil {
		t.Skip("no tar")
	}
	cfg := testCfg(t)
	work := t.TempDir()
	cfg.Machines[0].Clusters[0].WorkDir = work
	m, cl := &cfg.Machines[0], &cfg.Machines[0].Clusters[0]
	b := filepath.Join(work, "queue", "b1")
	pack := bytes.Repeat([]byte{0xfd, '7', 'z', 'X', 'Z', 0, '\n', 0x80}, 4096) // binary, newlines: copied byte for byte
	files := map[string][]byte{
		"c001/results.json":                         []byte("{}"),
		"c001/fixtures/s1.json":                     []byte("{}"),
		"c001/fixtures/2026-12-17-0320.tsdb.tar.xz": pack,
	}
	for p, c := range files {
		must(t, os.MkdirAll(filepath.Dir(filepath.Join(b, p)), 0o755))
		must(t, os.WriteFile(filepath.Join(b, p), c, 0o644))
	}
	var logs []string
	e, err := NewEngine(cfg, shellTransport{}, func(f string, a ...any) { logs = append(logs, f) })
	must(t, err)
	dst := t.TempDir()
	must(t, e.fetchArchive(context.Background(), m, cl, "b1", dst))
	if _, err := os.Stat(filepath.Join(dst, "c001/fixtures/s1.json")); err != nil {
		t.Errorf("the fixtures are not in the archive: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dst, "c001/fixtures/2026-12-17-0320.tsdb.tar.xz"))
	if err != nil || !bytes.Equal(got, pack) {
		t.Fatalf("pack: %d bytes, err %v, logs %v", len(got), err, logs)
	}
	if _, err := os.Stat(filepath.Join(b, "c001/fixtures/2026-12-17-0320.tsdb.tar.xz")); !os.IsNotExist(err) {
		t.Errorf("the pack must be removed from the machine once copied: %v", err)
	}
	if _, err := os.Stat(filepath.Join(b, "c001/fixtures/s1.json")); err != nil {
		t.Errorf("the batch's other files stay on the machine: %v", err)
	}
}

func TestParsePackListDropsOddPaths(t *testing.T) {
	out := "noise\n@@PACKS\n120 c001/fixtures/a.tsdb.tar.xz\n5 ../x.tsdb.tar.xz\n7 /abs/y.tsdb.tar.gz\n9 c001/fixtures/z.json\nbad line\n0 c001/fixtures/e.tsdb.tar.gz\n@@END\n"
	ps := ParsePackList(out)
	if len(ps) != 1 || ps[0].Path != "c001/fixtures/a.tsdb.tar.xz" || ps[0].Size != 120 {
		t.Errorf("packs %+v", ps)
	}
}
