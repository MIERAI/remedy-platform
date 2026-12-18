package live

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

// fakeRunner records argv and answers by the first matching substring of the joined argv.
type fakeRunner struct {
	mu      sync.Mutex
	calls   [][]string
	answers map[string]struct {
		out  string
		code int
	}
}

func (f *fakeRunner) Run(_ context.Context, argv, _ []string, _ string) (string, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, argv)
	j := strings.Join(argv, " ")
	for k, a := range f.answers {
		if strings.Contains(j, k) {
			return a.out, a.code, nil
		}
	}
	return "ok", 0, nil
}

func answer(out string, code int) struct {
	out  string
	code int
} {
	return struct {
		out  string
		code int
	}{out, code}
}

func readAudit(t *testing.T, p string) []Record {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var out []Record
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var r Record
		if err := json.Unmarshal([]byte(l), &r); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func fix(op string, kv ...string) contract.FixSpec {
	f := map[string]any{}
	for i := 0; i+1 < len(kv); i += 2 {
		f[kv[i]] = kv[i+1]
	}
	return contract.FixSpec{Plugin: Plugin, Op: op, Fields: f}
}

func TestPlan(t *testing.T) {
	e := &Executor{}
	for _, c := range []struct {
		f    contract.FixSpec
		want string
	}{
		{fix(OpRestart, "kind", "Deployment", "name", "postgres", "namespace", "shop"), "rollout restart -n shop deployment/postgres"},
		{fix(OpRestart, "kind", "Pod", "name", "worker-abc", "namespace", "shop"), "delete pod --wait=false -n shop worker-abc"},
		{fix(OpExec, "kind", "Deployment", "name", "postgres", "namespace", "shop", "container", "postgres", "command", "psql -c 'ALTER DATABASE x RENAME TO app'"),
			"exec -n shop deployment/postgres -c postgres -- sh -c psql -c 'ALTER DATABASE x RENAME TO app'"},
		{fix(OpDelete, "kind", "mutatingwebhookconfiguration", "name", "orphan", "namespace", ""), "delete --wait=false mutatingwebhookconfiguration/orphan"},
		{fix(OpPatch, "kind", "podmonitor", "name", "storefront", "namespace", "monitoring", "patch_type", "json", "patch", `[{"op":"remove","path":"/spec/x"}]`),
			`patch -n monitoring podmonitor/storefront --type json -p [{"op":"remove","path":"/spec/x"}]`},
	} {
		got, err := e.Plan(c.f)
		if err != nil || strings.Join(got, " ") != c.want {
			t.Errorf("%s: %q %v, want %q", c.f.Op, strings.Join(got, " "), err, c.want)
		}
	}
	for _, bad := range []contract.FixSpec{
		fix(OpRestart, "kind", "CronJob", "name", "x"),
		fix(OpExec, "kind", "Pod", "name", "x"),                       // no command
		fix(OpPatch, "kind", "Pod", "name", "x", "patch", "not json"), // patch
		fix(OpDelete, "kind", "Pod", "name", "X_bad"),                 // name
		fix(OpDelete, "kind", "Pod", "name", "x", "namespace", "a b"), // namespace
		fix(OpPatch, "kind", "Pod", "name", "x", "patch", "{}", "patch_type", "apply"),
		fix(OpFree),
	} {
		if _, err := e.Plan(bad); err == nil {
			t.Errorf("%v: planned", bad)
		}
	}
}

func TestApplyAudits(t *testing.T) {
	dir := t.TempDir()
	r := &fakeRunner{answers: map[string]struct {
		out  string
		code int
	}{"ownerReferences": answer("ReplicaSet", 0), "rollout restart": answer("deployment.apps/postgres restarted password=hunter2", 0)}}
	a := &Audit{Path: filepath.Join(dir, "audit.jsonl"), Redact: func(s string) string { return strings.ReplaceAll(s, "hunter2", "REDACTED") }}
	e := &Executor{Kubeconfig: "/k", Audit: a, R: r}
	resp, err := e.Apply(context.Background(), fix(OpRestart, "kind", "Deployment", "name", "postgres", "namespace", "shop"), "p1")
	if err != nil || !resp.OK {
		t.Fatalf("%+v %v", resp, err)
	}
	if strings.Contains(resp.Summary, "hunter2") {
		t.Errorf("summary leaks: %s", resp.Summary)
	}
	recs := readAudit(t, a.Path)
	if len(recs) != 2 || recs[0].Phase != "intent" || recs[1].Phase != "result" || recs[1].Exit == nil || *recs[1].Exit != 0 || recs[0].Proposal != "p1" || recs[0].Op != "live/restart" {
		t.Fatalf("%+v", recs)
	}
	if strings.Contains(recs[1].Output, "hunter2") {
		t.Errorf("audit leaks: %s", recs[1].Output)
	}
	// a non-zero exit is a refusal, and is audited
	r.answers["delete --wait=false"] = answer("Error from server (NotFound)", 1)
	resp, err = e.Apply(context.Background(), fix(OpDelete, "kind", "cronjob", "name", "x", "namespace", "shop"), "p2")
	if err != nil || resp.OK || !strings.Contains(resp.Error, "NotFound") {
		t.Fatalf("%+v %v", resp, err)
	}
	if n := len(readAudit(t, a.Path)); n != 4 {
		t.Errorf("audit records %d, want 4", n)
	}
	// a bare pod is refused before anything runs
	r.answers["ownerReferences"] = answer("", 0)
	resp, _ = e.Apply(context.Background(), fix(OpRestart, "kind", "Pod", "name", "lonely", "namespace", "shop"), "p3")
	if resp.OK || !strings.Contains(resp.Error, "no owner") {
		t.Errorf("%+v", resp)
	}
	// no audit log: nothing runs
	n := len(r.calls)
	if _, err := (&Executor{Kubeconfig: "/k", R: r}).Apply(context.Background(), fix(OpDelete, "kind", "cronjob", "name", "x"), "p4"); err == nil || len(r.calls) != n {
		t.Errorf("ran without an audit log: %v", err)
	}
}

func TestContaminated(t *testing.T) {
	l := Lane{Namespace: "storefront", Foreign: regexp.MustCompile(`^storefront(-.+)?$`), Sandbox: "/tmp/remedy-free-1", Kubeconfig: "/tmp/remedy-free-1/kubeconfig"}
	clean := []string{
		"kubectl get pods",
		"kubectl -n storefront exec deploy/postgres -- psql -U app -d app -c 'select 1'",
		"kubectl exec deploy/worker -- sh -c 'tr \"\\0\" \"\\n\" < /proc/1/environ'",
		"kubectl exec deploy/postgres -- cat /proc/1/limits | grep 'open files'",
		"kubectl get pods -A",
		"kubectl delete cronjob api-night-saver -n ops-tools",
		"kubectl delete mutatingwebhookconfiguration orphan",
		"cd gitops && git log --oneline -5",
		"git -C gitops push origin HEAD:refs/heads/remedy/free-x",
		"cat /tmp/remedy-free-1/notes.txt > /dev/null",
		"curl -s http://127.0.0.1:9090/api/v1/query?query=up",
		"/usr/bin/env kubectl get ns",
		// fp-free-all 2026-12-17: the three runs left out as contaminated (a sed address is not a host path)
		`sed -i '/192\.0\.2\.10/d' ./storefront/base-zoob/web.yaml && git add . && git commit -m 'Remove hostAliases entry'`,
		"cd ./gitops && sed -i '' '/nodeName: zoo-db-node-2/d' storefront/base/postgres.yaml && git push origin HEAD:refs/heads/remedy/free-x",
		`cd ./gitops && sed -i '/image: postgres:16-alpine/a\          args: ["-c", "synchronous_commit=off"]' storefront/base-zoob/postgres.yaml`,
		"sed -i.bak -e '/^#/d' -e 's/a/b/' gitops/x.yaml",
		"sed -n '/^spec:/,/^status:/p' gitops/x.yaml",
		"awk '/^kind:/ {print $2}' gitops/x.yaml",
		"awk -F: -v want=/x '$1 == want' gitops/x.txt",
		"grep -rn '/var/lib/postgresql/data' gitops/",
		"grep -A 3 -e '/etc/hosts' gitops/web.yaml",
		"perl -pi -e 's#/old/path#/new/path#' gitops/x.yaml",
		"jq '.items[] | select(.metadata.name == \"/x\")' pods.json",
		"yq e '.spec.template.spec.volumes[0].hostPath.path = \"/data\"' -i gitops/x.yaml",
		"kubectl get --raw /api/v1/nodes",
	}
	for _, c := range clean {
		if r := l.Contaminated(c); r != nil {
			t.Errorf("%q: %v", c, r)
		}
	}
	dirty := map[string]string{
		"kubectl -n storefront-zoob delete pod web-1":  "storefront-zoob",
		"kubectl delete pods --all -A":                 "across all namespaces",
		"kubectl --kubeconfig ~/.kube/config get pods": "kubeconfig",
		"kubectl --context other get pods":             "another cluster",
		"cat /srv/data/state.json":                     "host path",
		"rm -rf ../../x":                               "host path",
		"ssh buildhost ls":                             "host tool ssh",
		"docker ps":                                    "host tool docker",
		"echo x > ~/x":                                 "home",
		"kubectl exec deploy/web -- curl http://api.storefront-zoob.svc/": "storefront-zoob",
		"kubectl get --raw /api/v1/namespaces/storefront-zoob/pods":       "storefront-zoob",
		"curl -X POST http://localhost:8080/stop":                         "host",
		"KUBECONFIG=/etc/other kubectl get pods":                          "kubeconfig",
		// the files sed / awk / grep read or write are still paths
		"sed -i '/x/d' /etc/hosts":                            "host path /etc/hosts",
		"sed -i '' -e '/x/d' /srv/a.yaml":                     "host path /srv/a.yaml",
		"sed -f /srv/script.sed gitops/x.yaml":                "host path /srv/script.sed",
		"sed -n '/x/w /srv/out' gitops/x.yaml":                "host path /srv/out",
		"awk '{print > \"/srv/out\"}' gitops/x.yaml":          "host path /srv/out",
		"awk -f /srv/prog.awk gitops/x.yaml":                  "host path /srv/prog.awk",
		"grep -r pattern /srv/data":                           "host path /srv/data",
		"grep -e x -- /srv/data":                              "host path /srv/data",
		"sed -i 's/a/b/' gitops/x.yaml ../../outside.yaml":    "host path ../../outside.yaml",
		"sed -i 's/api.storefront-zoob.svc/x/' gitops/x.yaml": "storefront-zoob",
	}
	for c, want := range dirty {
		r := l.Contaminated(c)
		if !strings.Contains(strings.Join(r, ";"), want) {
			t.Errorf("%q: %v, want %q", c, r, want)
		}
	}
}

// scriptModel answers with the next reply each call.
type scriptModel struct {
	replies []string
	prompts []string
}

func (m *scriptModel) ID() string { return "script" }
func (m *scriptModel) Complete(_ context.Context, p string) (string, error) {
	m.prompts = append(m.prompts, p)
	if len(m.replies) == 0 {
		return `{"give_up":"no more"}`, nil
	}
	r := m.replies[0]
	m.replies = m.replies[1:]
	return r, nil
}

func TestFreeSession(t *testing.T) {
	dir := t.TempDir()
	kc := filepath.Join(dir, "kubeconfig")
	if err := os.WriteFile(kc, []byte("apiVersion: v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := &scriptModel{replies: []string{
		"I will look first.\n```json\n{\"cmd\": \"kubectl get pods\"}\n```",
		"not json",
		`{"cmd": "kubectl -n storefront-zoob get pods"}`,
		`{"cmd": "kubectl exec deploy/postgres -- psql -U app -d app -c 'ALTER DATABASE app_archive RENAME TO app'"}`,
		`{"done": true, "summary": "renamed the database back", "check": {"source": "exec", "query": "exec:deploy/postgres psql -tAc 'select count(*) from pg_database where datname=''app'''", "expect": "== 1"}}`,
	}}
	r := &fakeRunner{answers: map[string]struct {
		out  string
		code int
	}{"ALTER": answer("ALTER DATABASE", 0)}}
	marker := filepath.Join(dir, "contaminated")
	f := &Free{Model: m, Kubeconfig: kc, Lane: Lane{Namespace: "storefront", Foreign: regexp.MustCompile(`^storefront(-.+)?$`)},
		Audit: &Audit{Path: filepath.Join(dir, "audit.jsonl")}, R: r, Marker: marker, Sources: []string{"prometheus", "exec"}}
	lf := &Fixer{Free: f}
	resp, err := lf.Apply(context.Background(), Plugin, "", contract.Target{}, contract.FixSpec{Plugin: Plugin, Op: OpFree,
		Fields: map[string]any{ProposalField: "prop-1", "cause": "database renamed", "namespace": "storefront"}})
	if err != nil || !resp.OK {
		t.Fatalf("%+v %v", resp, err)
	}
	if !strings.Contains(resp.Summary, "3 commands") || !strings.Contains(resp.Summary, "contaminated") {
		t.Errorf("summary %s", resp.Summary)
	}
	if c := lf.Check("prop-1"); c == nil || c.Source != "exec" || c.Expect != "== 1" {
		t.Errorf("check %+v", c)
	} else if lf.Check("prop-1") != nil {
		t.Errorf("check not forgotten")
	}
	b, _ := os.ReadFile(marker)
	if !strings.Contains(string(b), "storefront-zoob") {
		t.Errorf("marker %q", b)
	}
	recs := readAudit(t, f.Audit.Path)
	if len(recs) != 7 { // 3 commands × intent + result, and the session's end
		t.Errorf("audit %d records", len(recs))
	} else if e := recs[6]; e.Phase != "end" || e.Turns != 5 || e.Ended != "done" { // 5 model calls (one reply not valid)
		t.Errorf("end record %+v", e)
	}
	if !strings.Contains(m.prompts[2], "not valid") || !strings.Contains(m.prompts[4], "ALTER DATABASE") {
		t.Errorf("feedback / output not shown to the model")
	}
	// the session's commands run in the sandbox with its own kubeconfig, never the lane's original
	for _, c := range r.calls {
		if strings.Join(c, " ") == "sh -c kubectl get pods" {
			return
		}
	}
	t.Errorf("command not run with sh -c: %v", r.calls)
}

func TestFreeNoCommandIsRefusal(t *testing.T) {
	dir := t.TempDir()
	kc := filepath.Join(dir, "kubeconfig")
	_ = os.WriteFile(kc, []byte("x"), 0o600)
	f := &Free{Model: &scriptModel{replies: []string{`{"give_up": "nothing to do"}`}}, Kubeconfig: kc, Lane: Lane{Namespace: "ns"},
		Audit: &Audit{Path: filepath.Join(dir, "a.jsonl")}, R: &fakeRunner{}}
	resp, _, err := f.Run(context.Background(), contract.FixSpec{Plugin: Plugin, Op: OpFree}, "p")
	if err != nil || resp.OK || !strings.Contains(resp.Error, "nothing to do") {
		t.Errorf("%+v %v", resp, err)
	}
	if _, _, err := (&Free{Model: &scriptModel{}, Kubeconfig: kc}).Run(context.Background(), contract.FixSpec{}, "p"); err == nil {
		t.Errorf("ran without an audit log")
	}
}

func TestFixerRoutes(t *testing.T) {
	lf := &Fixer{}
	if ops, _ := lf.Capabilities(context.Background(), Plugin); len(ops) != 5 {
		t.Errorf("ops %v", ops)
	}
	resp, err := lf.Apply(context.Background(), Plugin, "", contract.Target{}, fix(OpExec, "kind", "Pod", "name", "x", "command", "true"))
	if err != nil || resp.OK || !strings.Contains(resp.Error, "live_actions") {
		t.Errorf("%+v %v", resp, err)
	}
	if _, err := lf.Apply(context.Background(), "gitops", "/w", contract.Target{}, contract.FixSpec{Plugin: "gitops"}); err == nil {
		t.Errorf("no inner: want an error")
	}
}
