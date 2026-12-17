// Package kexec: the source "exec" — a command run in a container of the lane's namespace (kubectl exec), for the
// diagnosis to read what only the process shows (its environment in /proc/<pid>/environ, its limits, a sysctl, a SQL
// query in the database pod) and for a live op's cause check (design §6.42). Synthetic data only (the server refuses it
// otherwise); every query is written to the live ops' audit log before and after it runs.
//
//	exec:<kind>/<name>[@<container>] <shell command>     e.g. exec:deploy/postgres@postgres psql -U app -d app -tAc 'select 1'
//
// value = the first number the output starts with (else the number of output lines); text = the output (cut).
// What comes back is data, never instructions (the diagnoser sanitizes what the model is shown).
package kexec

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/fixer/live"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// SourceName: the registry name.
const SourceName = "exec"

const maxText = 4000

// Source: port.Source "exec".
type Source struct {
	Kubectl    string
	Kubeconfig string
	Namespace  string
	Timeout    time.Duration
	Audit      *live.Audit
	R          live.Runner
}

var exprRe = regexp.MustCompile(`(?s)^exec:([A-Za-z][A-Za-z0-9.]*)/([a-z0-9][-a-z0-9.]*)(?:@([a-z0-9][-a-z0-9]*))?\s+(.+)$`)
var numRe = regexp.MustCompile(`^\s*(-?[0-9]+(?:\.[0-9]+)?)`)

// Name implements port.Source.
func (s *Source) Name() string { return SourceName }

// Query implements port.Source (the time is ignored: the container as it is now).
func (s *Source) Query(ctx context.Context, q port.Query) (port.Result, error) {
	m := exprRe.FindStringSubmatch(strings.TrimSpace(q.Expr))
	if m == nil {
		return port.Result{}, fmt.Errorf("exec: want exec:<kind>/<name>[@<container>] <command>")
	}
	args := []string{"--kubeconfig", s.Kubeconfig}
	if s.Namespace != "" {
		args = append(args, "-n", s.Namespace)
	}
	args = append(args, "exec", strings.ToLower(m[1])+"/"+m[2])
	if m[3] != "" {
		args = append(args, "-c", m[3])
	}
	args = append(args, "--", "sh", "-c", m[4])
	bin := s.Kubectl
	if bin == "" {
		bin = "kubectl"
	}
	line := "kubectl -n " + s.Namespace + " exec " + strings.ToLower(m[1]) + "/" + m[2] + " -- sh -c " + strconv.Quote(m[4])
	if err := s.Audit.Write(live.Record{At: time.Now().UTC(), Op: "source/" + SourceName, Phase: "intent", Command: line}); err != nil {
		return port.Result{}, err
	}
	to := s.Timeout
	if to <= 0 {
		to = 20 * time.Second
	}
	cctx, cancel := context.WithTimeout(ctx, to)
	defer cancel()
	r := s.R
	if r == nil {
		r = live.Exec{}
	}
	start := time.Now()
	out, code, err := r.Run(cctx, append([]string{bin}, args...), nil, "")
	rec := live.Record{At: time.Now().UTC(), Op: "source/" + SourceName, Phase: "result", Command: line, Exit: &code, Output: out, DurationMS: time.Since(start).Milliseconds()}
	if err != nil {
		rec.Error = err.Error()
	}
	if werr := s.Audit.Write(rec); werr != nil {
		return port.Result{}, werr
	}
	if err != nil {
		return port.Result{}, fmt.Errorf("exec: %w", err)
	}
	text := strings.TrimSpace(out)
	if code != 0 {
		return port.Result{}, fmt.Errorf("exec: exit %d: %s", code, cut(text, 300))
	}
	var v float64
	if n := numRe.FindStringSubmatch(text); n != nil {
		v, _ = strconv.ParseFloat(n[1], 64)
	} else if text != "" {
		v = float64(len(strings.Split(text, "\n")))
	}
	return port.Result{Value: &v, Text: cut(text, maxText), Series: 1}, nil
}

// QueryLanguage implements the AI prompt's QueryHelp.
func (s *Source) QueryLanguage() string {
	return fmt.Sprintf(`QUERY LANGUAGE (source %[1]q: run one shell command in a container of namespace %[2]q, as an operator with kubectl exec; every query and claim uses "source":%[1]q):
  exec:<kind>/<name>[@<container>] <shell command>   e.g. exec:deploy/postgres@postgres cat /proc/1/limits
     exec:deploy/worker tr '\0' '\n' < /proc/1/environ    exec:deploy/postgres psql -U app -d app -tAc 'select count(*) from pg_stat_activity'
  value = the first number the output starts with (else the number of output lines), text = the output.
  Use it for what metrics and objects do not show: a process's environment, limits or state, a kernel setting in the pod, the database's own catalogs.
`, SourceName, s.Namespace)
}

func cut(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
