package kexec

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/fixer/live"
	"github.com/MIERAI/remedy-platform/internal/port"
)

type runner struct {
	argv []string
	out  string
	code int
}

func (r *runner) Run(_ context.Context, argv, _ []string, _ string) (string, int, error) {
	r.argv = argv
	return r.out, r.code, nil
}

func TestQuery(t *testing.T) {
	dir := t.TempDir()
	r := &runner{out: "3\n"}
	s := &Source{Kubeconfig: "/k", Namespace: "shop", Audit: &live.Audit{Path: filepath.Join(dir, "a.jsonl")}, R: r}
	res, err := s.Query(context.Background(), port.Query{Expr: "exec:deploy/postgres@postgres psql -tAc 'select count(*) from pg_database'"})
	if err != nil || res.Value == nil || *res.Value != 3 {
		t.Fatalf("%+v %v", res, err)
	}
	if got := strings.Join(r.argv, " "); got != "kubectl --kubeconfig /k -n shop exec deploy/postgres -c postgres -- sh -c psql -tAc 'select count(*) from pg_database'" {
		t.Errorf("argv %s", got)
	}
	r.out = "A=1\nB=2\n"
	if res, _ = s.Query(context.Background(), port.Query{Expr: "exec:pod/worker-1 tr '\\0' '\\n' < /proc/1/environ"}); *res.Value != 2 {
		t.Errorf("lines: %v", *res.Value)
	}
	r.code = 1
	if _, err := s.Query(context.Background(), port.Query{Expr: "exec:pod/x false"}); err == nil {
		t.Errorf("exit 1 accepted")
	}
	if _, err := s.Query(context.Background(), port.Query{Expr: "pod/x ls"}); err == nil {
		t.Errorf("bad expr accepted")
	}
	b, _ := os.ReadFile(s.Audit.Path)
	if n := strings.Count(string(b), "\n"); n != 6 {
		t.Errorf("audit lines %d", n)
	}
	if !strings.Contains(s.QueryLanguage(), `"shop"`) {
		t.Errorf("help")
	}
}
