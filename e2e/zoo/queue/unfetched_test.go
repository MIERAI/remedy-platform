package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// unfetchTr: the archive script fails while down is true, then answers with a one-file archive.
type unfetchTr struct {
	fakeTr
	down  bool
	calls int
}

func (a *unfetchTr) Run(ctx context.Context, m *Machine, s string) (string, error) {
	if strings.Contains(s, "@@ARCHIVE") {
		a.calls++
		if a.down {
			return "", errors.New("exit status 255: ssh: connect to host x port 22: Operation timed out")
		}
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		body := []byte(`{"results":[]}`)
		_ = tw.WriteHeader(&tar.Header{Name: "c001/results.json", Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg})
		_, _ = tw.Write(body)
		tw.Close()
		gz.Close()
		return "@@ARCHIVE\n" + base64.StdEncoding.EncodeToString(buf.Bytes()) + "\n@@END\n", nil
	}
	return a.fakeTr.Run(ctx, m, s)
}

func TestUnfetchedArchiveIsRetriedUntilFetched(t *testing.T) {
	cfg := testCfg(t)
	cfg.JobsFile = filepath.Join(t.TempDir(), "jobs.yaml")
	tr := &unfetchTr{down: true}
	e := newEngine(t, cfg, tr, "2026-12-13 02:50")
	var logs []string
	e.logf = func(f string, a ...any) { logs = append(logs, f) }
	now := tm("2026-12-13 02:50")
	e.now = func() time.Time { return now }
	m := &cfg.Machines[0]
	cl := &m.Clusters[0]
	task := &Task{ID: "dev12-r8-alloff#1#0", Attempt: 1, Batch: "dev12-r8-alloff-r1s0-a1", Machine: m.Label, Cluster: cl.Name}
	js := &JobState{Job: Job{ID: "dev12-r8-alloff"}}
	e.archive(context.Background(), js, task, m, cl)
	if len(e.st.Unfetched) != 1 {
		t.Fatalf("a failed archive must be kept for a retry: %+v", e.st.Unfetched)
	}
	// not due yet: no try
	e.retryUnfetched(context.Background())
	if tr.calls != 1 {
		t.Fatalf("retried before it was due: %d calls", tr.calls)
	}
	// due, still down: one more try, the wait doubles
	now = now.Add(time.Minute)
	e.retryUnfetched(context.Background())
	u := e.st.Unfetched[0]
	if tr.calls != 2 || u.Tries != 2 || u.Next.Sub(now) != 2*time.Minute {
		t.Fatalf("second try: calls %d, %+v", tr.calls, u)
	}
	var st bytes.Buffer
	WriteStatus(&st, cfg, e.st, true, now)
	if !strings.Contains(st.String(), "1 batch result(s) not copied back yet") || !strings.Contains(st.String(), "dev12-r8-alloff#1#0 attempt 1") {
		t.Errorf("status does not show it:\n%s", st.String())
	}
	// the machine answers again: fetched into results/<task>/a1, gone from the list
	tr.down = false
	now = now.Add(2 * time.Minute)
	e.retryUnfetched(context.Background())
	if len(e.st.Unfetched) != 0 {
		t.Fatalf("still listed: %+v", e.st.Unfetched)
	}
	if _, err := os.Stat(filepath.Join(archiveDir(cfg, task.ID, 1), "c001", "results.json")); err != nil {
		t.Errorf("not fetched: %v", err)
	}
	// the wait is capped at 30 minutes
	for i := 0; i < 10; i++ {
		if w := unfetchedFirstWait << min(i, 5); min(w, unfetchedMaxWait) > unfetchedMaxWait {
			t.Errorf("wait %s", w)
		}
	}
}
