// Package fixer: the port.Fixer client for fixer plugins speaking plugin/v1 over stdin/stdout.
//
// A plugin is an executable named remedy-fixer-<plugin>, looked up in Dir first and then on PATH.
// Every call runs the executable once with one PluginRequest on stdin and reads one PluginResponse
// from stdout. Responses are validated; Apply checks the plugin's capabilities first and, when the
// workdir is a git checkout, that the plugin changed no file it did not report.
package fixer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// Client implements port.Fixer.
type Client struct {
	Dir     string        // directory searched before PATH ("" = PATH only)
	Timeout time.Duration // per call; 0 = 60s
	MaxOut  int64         // stdout limit in bytes; 0 = 1 MiB
	// Log: where a plugin's own log lines (its stderr after a successful call) go; nil = slog.Default().
	Log *slog.Logger

	mu   sync.Mutex
	caps map[string][]string
}

var _ port.Fixer = (*Client)(nil)

// New returns a client looking in dir first.
func New(dir string) *Client { return &Client{Dir: dir} }

var pluginName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// Resolve returns the executable path for a plugin.
func (c *Client) Resolve(plugin string) (string, error) {
	if !pluginName.MatchString(plugin) {
		return "", fmt.Errorf("fixer: invalid plugin name %q", plugin)
	}
	name := "remedy-fixer-" + plugin
	if c.Dir != "" {
		p := filepath.Join(c.Dir, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	p, err := exec.LookPath(name)
	if err != nil {
		return "", fmt.Errorf("fixer: plugin %s not found (dir %q, PATH): %w", plugin, c.Dir, err)
	}
	return p, nil
}

type limitedWriter struct {
	buf   bytes.Buffer
	limit int64
	over  bool
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	if int64(w.buf.Len()+len(p)) > w.limit {
		w.over = true
		return 0, errors.New("output limit exceeded")
	}
	return w.buf.Write(p)
}

func (c *Client) call(ctx context.Context, plugin string, req contract.PluginRequest) (contract.PluginResponse, error) {
	var resp contract.PluginResponse
	exe, err := c.Resolve(plugin)
	if err != nil {
		return resp, err
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	limit := c.MaxOut
	if limit <= 0 {
		limit = 1 << 20
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	in, err := json.Marshal(req)
	if err != nil {
		return resp, err
	}
	cmd := exec.CommandContext(ctx, exe)
	cmd.Stdin = bytes.NewReader(in)
	cmd.Env = append(os.Environ(), i18n.EnvVar+"="+string(i18n.Current())) // the plugin writes in our language
	out := &limitedWriter{limit: limit}
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = out, &stderr
	cmd.WaitDelay = time.Second
	if req.Workdir != "" {
		cmd.Dir = req.Workdir
	}
	runErr := cmd.Run()
	switch {
	case ctx.Err() == context.DeadlineExceeded:
		return resp, fmt.Errorf("fixer: plugin %s %s: timed out after %s", plugin, req.Op, timeout)
	case out.over:
		return resp, fmt.Errorf("fixer: plugin %s %s: output larger than %d bytes", plugin, req.Op, limit)
	}
	dec := json.NewDecoder(bytes.NewReader(out.buf.Bytes()))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&resp); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if runErr != nil {
			return resp, fmt.Errorf("fixer: plugin %s %s: %v: %s", plugin, req.Op, runErr, msg)
		}
		return resp, fmt.Errorf("fixer: plugin %s %s: invalid response: %v", plugin, req.Op, err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return resp, fmt.Errorf("fixer: plugin %s %s: trailing data after the response", plugin, req.Op)
	}
	if resp.Schema != contract.SchemaPlugin {
		return resp, fmt.Errorf("fixer: plugin %s %s: schema %q, want %s", plugin, req.Op, resp.Schema, contract.SchemaPlugin)
	}
	if !resp.OK {
		if resp.Error == "" {
			resp.Error = "plugin reported failure without a message"
		}
		return resp, fmt.Errorf("fixer: plugin %s %s: %s", plugin, req.Op, resp.Error)
	}
	if runErr != nil {
		return resp, fmt.Errorf("fixer: plugin %s %s: ok response but exit: %v", plugin, req.Op, runErr)
	}
	c.forwardLog(plugin, req.Op, stderr.String())
	return resp, nil
}

// maxLogLines / maxLogLine: how much of a plugin's stderr is forwarded to the log after a successful call.
const maxLogLines, maxLogLine = 20, 512

// forwardLog: a successful plugin's stderr lines into the log (bounded; the text is the plugin's, data not
// instructions).
func (c *Client) forwardLog(plugin, op, stderr string) {
	log := c.Log
	if log == nil {
		log = slog.Default()
	}
	n := 0
	for _, l := range strings.Split(stderr, "\n") {
		if l = strings.TrimSpace(l); l == "" {
			continue
		}
		if n++; n > maxLogLines {
			log.Info("fixer: plugin log truncated", "plugin", plugin, "op", op)
			return
		}
		if len(l) > maxLogLine {
			l = l[:maxLogLine] + "…"
		}
		log.Info("fixer: plugin log", "plugin", plugin, "op", op, "line", l)
	}
}

// Capabilities returns the ops the plugin supports (cached per client).
func (c *Client) Capabilities(ctx context.Context, plugin string) ([]string, error) {
	c.mu.Lock()
	if ops, ok := c.caps[plugin]; ok {
		c.mu.Unlock()
		return ops, nil
	}
	c.mu.Unlock()
	resp, err := c.call(ctx, plugin, contract.PluginRequest{Schema: contract.SchemaPlugin, Op: "capabilities"})
	if err != nil {
		return nil, err
	}
	if len(resp.Ops) == 0 {
		return nil, fmt.Errorf("fixer: plugin %s: capabilities lists no ops", plugin)
	}
	c.mu.Lock()
	if c.caps == nil {
		c.caps = map[string][]string{}
	}
	c.caps[plugin] = resp.Ops
	c.mu.Unlock()
	return resp.Ops, nil
}

// Apply lands change in workdir through the plugin.
func (c *Client) Apply(ctx context.Context, plugin, workdir string, target contract.Target, change contract.FixSpec) (contract.PluginResponse, error) {
	if change.Plugin != "" && change.Plugin != plugin {
		return contract.PluginResponse{}, fmt.Errorf("fixer: change is for plugin %s, not %s", change.Plugin, plugin)
	}
	abs, err := filepath.Abs(workdir)
	if err != nil {
		return contract.PluginResponse{}, err
	}
	ops, err := c.Capabilities(ctx, plugin)
	if err != nil {
		return contract.PluginResponse{}, err
	}
	if !slices.Contains(ops, change.Op) {
		return contract.PluginResponse{}, fmt.Errorf("fixer: plugin %s does not support op %q (supports %s)", plugin, change.Op, strings.Join(ops, ", "))
	}
	resp, err := c.call(ctx, plugin, contract.PluginRequest{Schema: contract.SchemaPlugin, Op: "apply", Workdir: abs, Change: &change, Target: &target})
	if err != nil {
		return resp, err
	}
	if len(resp.FilesChanged) == 0 {
		return resp, fmt.Errorf("fixer: plugin %s apply: ok but no files_changed", plugin)
	}
	if strings.TrimSpace(resp.Summary) == "" {
		return resp, fmt.Errorf("fixer: plugin %s apply: ok but no summary", plugin)
	}
	for _, f := range resp.FilesChanged {
		clean := filepath.Clean(f)
		if filepath.IsAbs(f) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return resp, fmt.Errorf("fixer: plugin %s apply: file outside workdir: %q", plugin, f)
		}
		if _, err := os.Stat(filepath.Join(abs, clean)); err != nil {
			return resp, fmt.Errorf("fixer: plugin %s apply: reported file %q: %v", plugin, f, err)
		}
	}
	if err := checkGitChanges(ctx, abs, resp.FilesChanged); err != nil {
		return resp, fmt.Errorf("fixer: plugin %s apply: %w", plugin, err)
	}
	return resp, nil
}

// ErrNoChange: the plugin reported success but the checkout is unchanged — the change is already in place (an
// idempotent no-op apply). Terminal, not a failure to retry.
var ErrNoChange = errors.New("reported success but changed nothing")

// checkGitChanges: in a git checkout, every changed path must be one the plugin reported.
func checkGitChanges(ctx context.Context, dir string, reported []string) error {
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		return nil
	}
	cmd := exec.CommandContext(ctx, "git", "-c", "core.quotepath=off", "status", "--porcelain", "-z", "--untracked-files=all")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("git status: %v", err)
	}
	ok := map[string]bool{}
	for _, f := range reported {
		ok[filepath.ToSlash(filepath.Clean(f))] = true
	}
	var changed []string
	entries := strings.Split(string(out), "\x00")
	for i := 0; i < len(entries); i++ {
		e := entries[i]
		if len(e) < 4 {
			continue
		}
		path := e[3:]
		if e[0] == 'R' || e[0] == 'C' { // rename/copy: the next entry is the source path
			i++
		}
		changed = append(changed, path)
		if !ok[path] {
			return fmt.Errorf("changed %q without reporting it", path)
		}
	}
	if len(changed) == 0 {
		return ErrNoChange
	}
	return nil
}
