package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Pack: one TSDB pack of a batch, its path below the batch directory and its size on the machine.
type Pack struct {
	Path string
	Size int64
}

// PackListScript prints "<size> <path>" for every TSDB pack of the batch, between @@PACKS and @@END.
func PackListScript(cl *Cluster, batch string) string {
	return exports(map[string]string{"ZQ_BATCH": cl.WorkDir + "/queue/" + batch}) + `B=$(x "$ZQ_BATCH")
cd "$B" || exit 1
echo "@@PACKS"
for f in */fixtures/*.tsdb.tar.xz */fixtures/*.tsdb.tar.gz; do
  [ -f "$f" ] && echo "$(wc -c < "$f" | tr -d ' ') $f"
done
echo "@@END"
`
}

// ParsePackList reads PackListScript's output (paths that are not plain relative paths are dropped).
func ParsePackList(out string) []Pack {
	_, body, ok := strings.Cut(out, "@@PACKS\n")
	if !ok {
		return nil
	}
	body, _, _ = strings.Cut(body, "@@END")
	var ps []Pack
	for _, l := range strings.Split(body, "\n") {
		size, path, ok := strings.Cut(strings.TrimSpace(l), " ")
		if !ok {
			continue
		}
		n, err := strconv.ParseInt(size, 10, 64)
		if err != nil || n <= 0 || !packPathOK(path) {
			continue
		}
		ps = append(ps, Pack{Path: path, Size: n})
	}
	return ps
}

func packPathOK(p string) bool {
	c := filepath.Clean(p)
	return c == p && !filepath.IsAbs(c) && !strings.HasPrefix(c, "..") && !strings.ContainsAny(c, "'\"\\$`\n") &&
		(strings.HasSuffix(c, ".tsdb.tar.xz") || strings.HasSuffix(c, ".tsdb.tar.gz"))
}

// PackCatScript prints one pack (raw bytes: streamed, never through the archive's base64).
func PackCatScript(cl *Cluster, batch, path string) string {
	return exports(map[string]string{"ZQ_BATCH": cl.WorkDir + "/queue/" + batch, "ZQ_PACK": path}) + `B=$(x "$ZQ_BATCH")
exec cat "$B/$ZQ_PACK"
`
}

// PackRemoveScript removes one pack from the machine if it still has the size that was copied.
func PackRemoveScript(cl *Cluster, batch, path string, size int64) string {
	return exports(map[string]string{"ZQ_BATCH": cl.WorkDir + "/queue/" + batch, "ZQ_PACK": path, "ZQ_SIZE": strconv.FormatInt(size, 10)}) + `B=$(x "$ZQ_BATCH")
F="$B/$ZQ_PACK"
[ -f "$F" ] && [ "$(wc -c < "$F" | tr -d ' ')" = "$ZQ_SIZE" ] && rm -f "$F" && echo removed
`
}

// freeGB: free space of the file system holding dir (or its nearest existing parent), in GB.
func freeGB(dir string) (int64, bool) {
	for d := dir; ; d = filepath.Dir(d) {
		var s syscall.Statfs_t
		if err := syscall.Statfs(d, &s); err == nil {
			// Bsize is int64 on linux and uint32 on darwin: uint64 is a real conversion on both.
			return int64(s.Bavail * uint64(s.Bsize) >> 30), true
		}
		if d == filepath.Dir(d) {
			return 0, false
		}
	}
}

// Unfetched: the archive of one batch attempt that could not be copied to the controller when the batch ended.
// 2026-12-13: an ssh failure at that moment (exit 255) left seven batches' results on their machines; the tasks were
// done and nothing showed it, until a scoring found runs missing. The batch directory stays on the machine, so the
// controller tries again: one minute after the failure, then doubling up to 30 minutes, without end; status and the
// metrics show what is still not fetched.
type Unfetched struct {
	Job     string    `json:"job"`
	Task    string    `json:"task"`
	Attempt int       `json:"attempt"`
	Batch   string    `json:"batch"`
	Machine string    `json:"machine"`
	Cluster string    `json:"cluster"`
	Since   time.Time `json:"since"`
	Tries   int       `json:"tries"`
	Next    time.Time `json:"next"`
	Err     string    `json:"err"`
}

const (
	unfetchedFirstWait = time.Minute
	unfetchedMaxWait   = 30 * time.Minute
)

func archiveDir(cfg *Config, task string, attempt int) string {
	return filepath.Join(cfg.StateDir, "results", batchSafe.ReplaceAllString(task, "_"), fmt.Sprintf("a%d", attempt))
}

// fetchArchive copies the batch's result files from its machine into dir, then its TSDB packs (fetchPacks).
func (e *Engine) fetchArchive(ctx context.Context, m *Machine, cl *Cluster, batch, dir string) error {
	out, err := e.tr.Run(ctx, m, ArchiveScript(cl, batch))
	if err == nil {
		err = ExtractArchive(out, dir)
	}
	if err == nil {
		e.fetchPacks(ctx, m, cl, batch, dir)
	}
	return err
}

// Streamer: a transport that can copy a script's (large) output into a file without holding it in memory.
type Streamer interface {
	Stream(ctx context.Context, m *Machine, script string, w io.Writer) error
}

// packMinFreeGB: below this much free space on the controller a TSDB pack stays on its machine (logged).
const packMinFreeGB = 20

// fetchPacks streams the batch's TSDB packs (<batch>/*/fixtures/*.tsdb.tar.*, written by the runner with
// ZOO_FIXTURE_TSDB=on) into dir and removes each from the machine once its copy has the size the machine reported:
// the machine's disk keeps no pack, the controller one per run. Best effort: a failure is logged and the pack stays
// on the machine (the next fetch of the archive — rearchive — tries again).
func (e *Engine) fetchPacks(ctx context.Context, m *Machine, cl *Cluster, batch, dir string) {
	st, ok := e.tr.(Streamer)
	if !ok {
		return
	}
	out, err := e.tr.Run(ctx, m, PackListScript(cl, batch))
	if err != nil {
		e.logf("batch %s: tsdb packs not listed: %v", batch, err)
		return
	}
	for _, p := range ParsePackList(out) {
		if free, ok := freeGB(dir); ok && free < packMinFreeGB {
			e.logf("batch %s: tsdb pack %s left on %s: %d GB free on the controller (< %d)", batch, p.Path, m.Label, free, packMinFreeGB)
			return
		}
		dst := filepath.Join(dir, filepath.FromSlash(p.Path))
		if err := e.fetchPack(ctx, st, m, cl, batch, p, dst); err != nil {
			e.logf("batch %s: tsdb pack %s not fetched: %v (left on %s)", batch, p.Path, err, m.Label)
			continue
		}
		e.logf("batch %s: tsdb pack %s fetched (%d MB)", batch, p.Path, p.Size>>20)
	}
}

func (e *Engine) fetchPack(ctx context.Context, st Streamer, m *Machine, cl *Cluster, batch string, p Pack, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp := dst + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	err = st.Stream(ctx, m, PackCatScript(cl, batch, p.Path), f)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		var fi os.FileInfo
		if fi, err = os.Stat(tmp); err == nil && fi.Size() != p.Size {
			err = fmt.Errorf("copied %d bytes, the machine has %d", fi.Size(), p.Size)
		}
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		return err
	}
	if out, err := e.tr.Run(ctx, m, PackRemoveScript(cl, batch, p.Path, p.Size)); err != nil || !strings.Contains(out, "removed") {
		e.logf("batch %s: tsdb pack %s fetched but not removed from %s: %v", batch, p.Path, m.Label, err)
	}
	return nil
}

func (e *Engine) addUnfetched(job string, t *Task, err error) {
	for _, u := range e.st.Unfetched {
		if u.Task == t.ID && u.Attempt == t.Attempt {
			return
		}
	}
	e.st.Unfetched = append(e.st.Unfetched, Unfetched{Job: job, Task: t.ID, Attempt: t.Attempt, Batch: t.Batch, Machine: t.Machine,
		Cluster: t.Cluster, Since: e.now(), Tries: 1, Next: e.now().Add(unfetchedFirstWait), Err: firstLine(err.Error())})
}

// retryUnfetched tries every unfetched archive that is due.
func (e *Engine) retryUnfetched(ctx context.Context) {
	keep := e.st.Unfetched[:0]
	for _, u := range e.st.Unfetched {
		if e.now().Before(u.Next) {
			keep = append(keep, u)
			continue
		}
		m := e.cfg.Machine(u.Machine)
		var cl *Cluster
		if m != nil {
			cl = findCluster(m, u.Cluster)
		}
		var err error
		if cl == nil {
			err = fmt.Errorf("%s/%s is not in the config", u.Machine, u.Cluster)
		} else {
			err = e.fetchArchive(ctx, m, cl, u.Batch, archiveDir(e.cfg, u.Task, u.Attempt))
		}
		if err == nil {
			e.logf("task %s: archive of attempt %d fetched on try %d (%s after the batch ended)", u.Task, u.Attempt, u.Tries+1, fmtDur(e.now().Sub(u.Since).Seconds()))
			continue
		}
		u.Tries++
		u.Err = firstLine(err.Error())
		wait := unfetchedFirstWait << min(u.Tries-1, 5)
		u.Next = e.now().Add(min(wait, unfetchedMaxWait))
		e.logf("task %s: archive of attempt %d still not fetched (try %d): %s; next try %s", u.Task, u.Attempt, u.Tries, u.Err, u.Next.Local().Format("15:04"))
		keep = append(keep, u)
	}
	e.st.Unfetched = keep
}
