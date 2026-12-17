package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// A job's knowledge directory is checked, shipped next to the batch (rules/*.yaml + overrides.yaml) and handed to the
// runner as ZOO_KNOWLEDGE_DIR.
func TestJobKnowledgeShipped(t *testing.T) {
	cfg := testCfg(t)
	led, _ := LoadLedger(cfg.StateDir)
	k := filepath.Join(t.TempDir(), "know")
	if err := cfg.CheckJob(job("k1", "main", func(j *Job) { j.Knowledge = k }), led); err == nil {
		t.Error("a knowledge dir without rules/ accepted")
	}
	must(t, os.MkdirAll(filepath.Join(k, "rules"), 0o755))
	must(t, os.WriteFile(filepath.Join(k, "rules", "learned-a.yaml"), []byte("schema: rule/v1\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(k, "rules", "notes.txt"), []byte("not shipped"), 0o644))
	must(t, os.WriteFile(filepath.Join(k, "overrides.yaml"), []byte("schema: knowledge-overrides/v1\n"), 0o644))
	j := job("k1", "main", func(j *Job) { j.Knowledge = k })
	if err := cfg.CheckJob(j, led); err != nil {
		t.Fatal(err)
	}
	both := job("k2", "main", func(j *Job) { j.Knowledge = k; j.Env = map[string]string{"ZOO_KNOWLEDGE_DIR": "/x"} })
	if err := cfg.CheckJob(both, led); err == nil {
		t.Error("knowledge and env ZOO_KNOWLEDGE_DIR together accepted")
	}

	m, cl := &cfg.Machines[0], &cfg.Machines[0].Clusters[0]
	p := Plan{Job: j, Machine: m, Cluster: cl, Batch: "k1-r1s0-a1", IDs: []string{"a1"}, Lanes: 1, KnowledgeDir: k}
	env, err := p.BatchEnv()
	if err != nil {
		t.Fatal(err)
	}
	if env["ZQ_KNOWLEDGEDIR"] != cl.WorkDir+"/queue-knowledge/k1" {
		t.Errorf("ZQ_KNOWLEDGEDIR %q", env["ZQ_KNOWLEDGEDIR"])
	}
	s, err := p.LaunchScript()
	if err != nil {
		t.Fatal(err)
	}
	_, body, ok := strings.Cut(s, "<<'ZQ_EOF_KNOW' | tar -xz -C \"$K\"\n")
	if !ok {
		t.Fatalf("no knowledge archive in\n%s", s)
	}
	body, _, _ = strings.Cut(body, "\nZQ_EOF_KNOW")
	raw, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(body), ""))
	if err != nil {
		t.Fatal(err)
	}
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
	}
	sort.Strings(names)
	if strings.Join(names, ",") != "overrides.yaml,rules/learned-a.yaml" {
		t.Errorf("shipped %v", names)
	}
	if bash, err := exec.LookPath("bash"); err == nil {
		c := exec.Command(bash, "-n")
		c.Stdin = strings.NewReader(script("common.sh") + s)
		if out, err := c.CombinedOutput(); err != nil {
			t.Errorf("bash -n: %v %s", err, out)
		}
	}
	// without a knowledge dir nothing changes
	p.KnowledgeDir = ""
	if s, _ := p.LaunchScript(); strings.Contains(s, "queue-knowledge") {
		t.Error("knowledge shipped without a knowledge dir")
	}
}
