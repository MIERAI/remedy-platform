// Package pgobserve: a read-only view of what the database is doing right now, as a source the AI diagnoser can
// query (source "pg"), for the case the metrics cannot give it: a long read that holds a lock a DDL waits for also
// stalls the exporter's own queries, the series disappear and the db_state context can only say "unavailable".
//
//	pg:activity      non-idle sessions of the database: state, what they wait for, ages, query text
//	pg:blocking      who waits for whom: blocked session, its blocker (state, transaction age), both query texts
//	pg:idle_in_tx    sessions idle in a transaction (they hold locks and snapshots) and for how long
//
// Rules, enforced here:
//   - the model never writes SQL: the three queries are fixed in this file, the model only names one;
//   - the connection is the operator's: a command prefix (e.g. kubectl exec ... psql -U <monitoring role> -d <db>) to which
//     only "-X -A -t -F | -c <fixed SQL>" is appended; the session is read-only with a statement and a lock timeout;
//   - query texts are cut, and every string and number literal in them is replaced by "?" (no values leave this package);
//   - what comes back is data, never instructions (the diagnoser sanitizes what the model is shown).
package pgobserve

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/port"
)

// SourceName: the registry name (the AI's "source").
const SourceName = "pg"

const (
	DefaultTimeout = 15 * time.Second
	maxRows        = 30
	maxLine        = 300
	// Session options of every query: read-only, bounded.
	SessionOptions = "-c default_transaction_read_only=on -c statement_timeout=3000 -c lock_timeout=1000 -c idle_in_transaction_session_timeout=5000"
)

// Queries: name → SQL. Fixed. Columns are separated by "|" (psql -A -F '|').
var Queries = map[string]string{
	"activity": `select pid, state, coalesce(wait_event_type,'-')||'/'||coalesce(wait_event,'-'), coalesce(round(extract(epoch from now()-xact_start))::text,'-'), ` +
		`coalesce(round(extract(epoch from now()-query_start))::text,'-'), left(regexp_replace(query,'\s+',' ','g'),200) ` +
		`from pg_stat_activity where datname=current_database() and pid<>pg_backend_pid() and state<>'idle' order by xact_start nulls last limit 30`,
	"blocking": `select blocked.pid, blocking.pid, blocking.state, coalesce(round(extract(epoch from now()-blocking.xact_start))::text,'-'), ` +
		`coalesce(round(extract(epoch from now()-blocked.query_start))::text,'-'), left(regexp_replace(blocked.query,'\s+',' ','g'),200), ` +
		`left(regexp_replace(blocking.query,'\s+',' ','g'),200) ` +
		`from pg_stat_activity blocked join lateral unnest(pg_blocking_pids(blocked.pid)) b(pid) on true ` +
		`join pg_stat_activity blocking on blocking.pid=b.pid where blocked.datname=current_database() limit 30`,
	"idle_in_tx": `select pid, coalesce(round(extract(epoch from now()-xact_start))::text,'-'), coalesce(round(extract(epoch from now()-state_change))::text,'-'), ` +
		`left(regexp_replace(query,'\s+',' ','g'),200) from pg_stat_activity where datname=current_database() and state like 'idle in transaction%' ` +
		`order by xact_start limit 30`,
}

// Header of each query's columns, for the text the model reads.
var header = map[string]string{
	"activity":   "pid | state | wait(type/event) | transaction age s | query age s | query",
	"blocking":   "blocked pid | blocking pid | blocker state | blocker transaction age s | blocked query age s | blocked query | blocker's last query",
	"idle_in_tx": "pid | transaction age s | idle for s | last query",
}

// Runner runs the operator's command with the fixed SQL appended (exec in production, a fake in tests).
type Runner interface {
	Run(ctx context.Context, command []string, sql string) ([]byte, error)
}

// Exec: runs command + "-X -A -t -F | -c <sql>" with the session options in PGOPTIONS.
type Exec struct{ Timeout time.Duration }

// Run implements Runner.
func (e Exec) Run(ctx context.Context, command []string, sql string) ([]byte, error) {
	if len(command) == 0 {
		return nil, fmt.Errorf("pg: no command configured")
	}
	to := e.Timeout
	if to <= 0 {
		to = DefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, to)
	defer cancel()
	args := append(append([]string{}, command[1:]...), "-X", "-A", "-t", "-F", "|", "-c", sql)
	var out, errb bytes.Buffer
	cmd := exec.CommandContext(ctx, command[0], args...)
	cmd.Env = append(cmd.Environ(), "PGOPTIONS="+SessionOptions)
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("pg: %v: %s", err, strings.TrimSpace(errb.String()))
	}
	return out.Bytes(), nil
}

// Source: port.Source "pg". Command is the connection prefix (the operator's).
type Source struct {
	Command []string
	R       Runner
}

var exprRe = regexp.MustCompile(`^pg:([a-z_]+)$`)

// Name implements port.Source.
func (s *Source) Name() string { return SourceName }

// Query implements port.Source (the time is ignored: the database as it is now).
func (s *Source) Query(ctx context.Context, q port.Query) (port.Result, error) {
	m := exprRe.FindStringSubmatch(strings.TrimSpace(q.Expr))
	sql, ok := Queries[""]
	if m != nil {
		sql, ok = Queries[m[1]]
	}
	if m == nil || !ok {
		return port.Result{}, fmt.Errorf("pg: want pg:activity, pg:blocking or pg:idle_in_tx")
	}
	out, err := s.R.Run(ctx, s.Command, sql)
	if err != nil {
		return port.Result{}, err
	}
	rows := Redact(string(out))
	if len(rows) > maxRows {
		rows = rows[:maxRows]
	}
	v := float64(len(rows))
	text := ""
	if len(rows) > 0 {
		text = header[m[1]] + "\n" + strings.Join(rows, "\n")
	}
	return port.Result{Value: &v, Text: text, Series: len(rows)}, nil
}

var (
	strLit = regexp.MustCompile(`'(?:[^']|'')*'`)
	numLit = regexp.MustCompile(`\b\d+(?:\.\d+)?\b`)
)

// Redact: per row, the query columns lose their literals. The pid / age columns are numbers by design, so the
// numbers are masked only in the text after the fifth column.
func Redact(out string) []string {
	var rows []string
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		if strings.TrimSpace(l) == "" {
			continue
		}
		cols := strings.Split(l, "|")
		for i := range cols {
			if i >= 5 || (len(cols) <= 4 && i == len(cols)-1) { // query text columns
				cols[i] = numLit.ReplaceAllString(strLit.ReplaceAllString(cols[i], "?"), "?")
			}
		}
		l = strings.Join(cols, " | ")
		if r := []rune(l); len(r) > maxLine {
			l = string(r[:maxLine]) + "…"
		}
		rows = append(rows, l)
	}
	return rows
}

// QueryLanguage implements the prompt's QueryHelp.
func (s *Source) QueryLanguage() string {
	return fmt.Sprintf(`QUERY LANGUAGE (source %[1]q: what the database is doing right now, read-only, fixed queries; every query and claim uses "source":%[1]q):
  pg:activity    non-idle sessions: state, what they wait for, transaction and query ages, query text
  pg:blocking    who waits for whom: blocked session, its blocker (state, transaction age), both query texts
  pg:idle_in_tx  sessions idle in a transaction and for how long
  value = number of rows (">= 1" means "occurs"), text = the rows. String and number literals in query texts are masked.
  Use it when the database metrics are missing or unavailable (a stuck exporter is itself a symptom of a lock) or to find
  the blocker of a waiting statement; a blocker that is idle in a transaction or a long read is what to name, with its age.
`, SourceName)
}
