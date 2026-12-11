package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// archiveReply: what ArchiveScript prints for a tree with the given files.
func archiveReply(t *testing.T, files map[string]string) string {
	t.Helper()
	var raw bytes.Buffer
	gz := gzip.NewWriter(&raw)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		must(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body))}))
		_, err := tw.Write([]byte(body))
		must(t, err)
	}
	must(t, tw.Close())
	must(t, gz.Close())
	return "@@ARCHIVE\n" + base64.StdEncoding.EncodeToString(raw.Bytes()) + "\n@@END\n"
}

type archTr struct {
	fakeTr
	reply map[string]string // batch -> archive output
	asked []string
}

func (a *archTr) Run(ctx context.Context, m *Machine, s string) (string, error) {
	if strings.Contains(s, "@@ARCHIVE") {
		for b, out := range a.reply {
			if strings.Contains(s, "/queue/"+b+"'") {
				a.asked = append(a.asked, b)
				return out, nil
			}
		}
		return "", os.ErrNotExist
	}
	return a.fakeTr.Run(ctx, m, s)
}

func TestRearchiveFetchesFinishedTasksOnly(t *testing.T) {
	cfg := testCfg(t)
	e := newEngine(t, cfg, &archTr{}, "2026-12-11 12:00")
	done := &Task{ID: "j#1#0", Job: "j", Status: TaskDone, Attempt: 1, Machine: "m1", Cluster: "c1", Batch: "j-r1s0-a1"}
	fed := &Task{ID: "j#1#1", Job: "j", Status: TaskDone, Attempt: 1, Machine: "m1", Cluster: "c1", Batch: "j-r1s0-a1", Host: "j#1#0"}
	running := &Task{ID: "j#1#2", Job: "j", Status: TaskRunning, Attempt: 1, Machine: "m1", Cluster: "c1", Batch: "j-r1s2-a1"}
	gone := &Task{ID: "j#1#3", Job: "j", Status: TaskDone, Attempt: 1, Machine: "m1", Cluster: "nope", Batch: "j-r1s3-a1"}
	e.st.Jobs["j"] = &JobState{Job: Job{ID: "j"}, Tasks: []*Task{done, fed, running, gone}}
	tr := &archTr{reply: map[string]string{"j-r1s0-a1": archiveReply(t, map[string]string{"c001/s1/state/ai-runs/sym-1.json": `{"turns":3}`})}}
	e.tr = tr
	n, failed, err := e.Rearchive(context.Background(), "j")
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 || failed != 1 {
		t.Errorf("done %d failed %d: the finished task is fetched, the task on a cluster that is not in the config counts as failed, the fed and the running ones are skipped", n, failed)
	}
	if len(tr.asked) != 1 {
		t.Errorf("asked %v", tr.asked)
	}
	b, err := os.ReadFile(filepath.Join(cfg.StateDir, "results", "j_1_0", "a1", "c001", "s1", "state", "ai-runs", "sym-1.json"))
	if err != nil || string(b) != `{"turns":3}` {
		t.Errorf("the extracted file: %q %v", b, err)
	}
	if _, _, err := e.Rearchive(context.Background(), "nope"); err == nil {
		t.Error("an unknown job is an error")
	}
}

func TestRearchiveOneMachineOffDoesNotStopTheRest(t *testing.T) {
	cfg := testCfg(t)
	e := newEngine(t, cfg, &archTr{}, "2026-12-11 12:00")
	a := &Task{ID: "k#1#0", Job: "k", Status: TaskDone, Attempt: 1, Machine: "m1", Cluster: "c1", Batch: "k-r1s0-a1"}
	b := &Task{ID: "k#1#1", Job: "k", Status: TaskDone, Attempt: 1, Machine: "m2", Cluster: "c1", Batch: "k-r1s1-a1"}
	e.st.Jobs["k"] = &JobState{Job: Job{ID: "k"}, Tasks: []*Task{a, b}}
	e.tr = &archTr{reply: map[string]string{"k-r1s1-a1": archiveReply(t, map[string]string{"c001/results.json": "{}"})}} // the first machine does not answer
	n, failed, err := e.Rearchive(context.Background(), "k")
	if err != nil || n != 1 || failed != 1 {
		t.Errorf("done %d failed %d err %v", n, failed, err)
	}
}
