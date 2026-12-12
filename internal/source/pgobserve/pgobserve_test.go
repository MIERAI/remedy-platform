package pgobserve

import (
	"context"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/port"
)

type fakeRun struct {
	out  string
	sqls []string
	cmds [][]string
}

func (f *fakeRun) Run(_ context.Context, c []string, sql string) ([]byte, error) {
	f.sqls = append(f.sqls, sql)
	f.cmds = append(f.cmds, c)
	return []byte(f.out), nil
}

func q(s *Source, e string) (port.Result, error) {
	return s.Query(context.Background(), port.Query{Expr: e})
}

func TestBlockingRowsAndRedaction(t *testing.T) {
	f := &fakeRun{out: "41|40|idle in transaction|312|290|alter table orders add column x int default 7|select * from orders where customer='alice@example.com' and id=42\n"}
	s := &Source{Command: []string{"kubectl", "exec", "pg", "--", "psql"}, R: f}
	r, err := q(s, "pg:blocking")
	if err != nil || *r.Value != 1 {
		t.Fatalf("%+v %v", r, err)
	}
	if !strings.Contains(r.Text, "blocked pid | blocking pid") || !strings.Contains(r.Text, "idle in transaction") || !strings.Contains(r.Text, "312") {
		t.Errorf("header, blocker state and age must be in the text: %s", r.Text)
	}
	if strings.Contains(r.Text, "alice@example.com") || strings.Contains(r.Text, "id=42") || strings.Contains(r.Text, "default 7") {
		t.Errorf("literals must be masked: %s", r.Text)
	}
	if f.sqls[0] != Queries["blocking"] || f.cmds[0][0] != "kubectl" {
		t.Errorf("the fixed SQL and the operator's command: %v %v", f.sqls, f.cmds)
	}
}

func TestOnlyNamedFixedQueries(t *testing.T) {
	f := &fakeRun{}
	s := &Source{R: f}
	for _, e := range []string{"pg:", "pg:drop", "pg:blocking; drop table x", "select 1", "pg:activity extra", "pg:Activity"} {
		if _, err := q(s, e); err == nil {
			t.Errorf("%q must be refused", e)
		}
	}
	if len(f.sqls) != 0 {
		t.Errorf("a refused query never reaches the database: %v", f.sqls)
	}
	for _, n := range []string{"activity", "blocking", "idle_in_tx"} {
		if r, err := q(s, "pg:"+n); err != nil || *r.Value != 0 {
			t.Errorf("%s: %+v %v", n, r, err)
		}
	}
}

func TestFixedSQLIsReadOnly(t *testing.T) {
	for n, sql := range Queries {
		l := strings.ToLower(sql)
		if !strings.HasPrefix(l, "select ") {
			t.Errorf("%s is not a select", n)
		}
		for _, bad := range []string{"insert ", "update ", "delete ", "drop ", "alter ", "truncate ", "pg_terminate", "pg_cancel", ";"} {
			if strings.Contains(l, bad) {
				t.Errorf("%s contains %q", n, bad)
			}
		}
	}
	if !strings.Contains(SessionOptions, "default_transaction_read_only=on") || !strings.Contains(SessionOptions, "statement_timeout") {
		t.Error("session options must make the session read-only and bounded")
	}
}

func TestFreeSQLAcceptedAndRejected(t *testing.T) {
	for _, ok := range []string{"select pid, state from pg_stat_activity", "SELECT 1;", "with x as (select 1) select * from x", "explain select * from orders",
		"show max_connections", "select * from pg_locks where granted = false", "select pg_blocking_pids(41)"} {
		if _, err := ValidateSQL(ok); err != nil {
			t.Errorf("%q must be accepted: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "drop table orders", "update orders set a=1", "select 1; select 2", "select pg_terminate_backend(41)", "select set_config('a','b',false)",
		"select pg_read_file('/etc/passwd')", "copy orders to '/tmp/x'", "select nextval('s')", "select dblink('x','y')", "insert into t values (1)", "delete from t", "set default_transaction_read_only=off",
		strings.Repeat("select 1 ", 400)} {
		if _, err := ValidateSQL(bad); err == nil {
			t.Errorf("%q must be rejected", bad)
		}
	}
}

func TestFreeSQLOnlyWhenEnabledAndRawKeepsLiterals(t *testing.T) {
	f := &fakeRun{out: "customer|n\nalice@example.com|42\n"}
	off := &Source{R: f}
	if _, err := q(off, "pg:sql:select 1"); err == nil {
		t.Error("free statements are off by default")
	}
	if len(f.sqls) != 0 {
		t.Error("a refused statement never reaches the database")
	}
	on := &Source{R: f, Free: true, Raw: true}
	r, err := q(on, "pg:sql:select customer, count(*) n from orders group by 1")
	if err != nil || *r.Value != 2 || !strings.Contains(r.Text, "alice@example.com|42") {
		t.Fatalf("raw keeps the values: %+v %v", r, err)
	}
	if f.sqls[0] != "select customer, count(*) n from orders group by 1" {
		t.Errorf("the model's statement is run as written: %q", f.sqls[0])
	}
	if _, err := q(on, "pg:sql:drop table orders"); err == nil {
		t.Error("a write is refused even in free mode")
	}
	if !strings.Contains(on.QueryLanguage(), "pg:sql:<statement>") || strings.Contains((&Source{}).QueryLanguage(), "pg:sql") {
		t.Error("the query language mentions pg:sql only when it is enabled")
	}
}
