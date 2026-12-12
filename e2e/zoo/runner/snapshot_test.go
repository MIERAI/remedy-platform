package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/source/kubeobj"
	"github.com/MIERAI/remedy-platform/internal/source/pgobserve"
)

func testSnapshot(t *testing.T) string {
	t.Helper()
	snap := t.TempDir()
	write := func(rel, body string) {
		p := filepath.Join(snap, rel)
		must(t, os.MkdirAll(filepath.Dir(p), 0o755))
		must(t, os.WriteFile(p, []byte(body), 0o644))
	}
	write("kube/pods.json", `{"apiVersion":"v1","kind":"List","items":[{"metadata":{"name":"web-1","namespace":"shop"}},{"metadata":{"name":"api-1","namespace":"shop"}},{"metadata":{"name":"other","namespace":"elsewhere"}}]}`)
	write("kube/nodes.json", `{"apiVersion":"v1","kind":"List","items":[{"metadata":{"name":"node-1"}}]}`)
	write("logs/shop/web-1/web.log", "l1\nl2\nl3\nl4\n")
	write("logs/shop/web-1/web.prev.log", "old1\nold2\n")
	write("pg/blocking.out", "41|40|idle in transaction|312|290|alter table|select 1\n")
	return snap
}

func TestFakeKubectlGetFiltersByNamespaceAndKnowsClusterScope(t *testing.T) {
	snap := testSnapshot(t)
	run := func(args ...string) (string, string, int) {
		var o, e bytes.Buffer
		c := fakeKubectl(snap, args, &o, &e)
		return o.String(), e.String(), c
	}
	if _, _, c := run("--kubeconfig", "x", "--request-timeout", "20s", "get", "pods", "-n", "shop"); c != 0 { // the logs source writes it as two words
		t.Fatalf("--request-timeout with a separate value must be ignored: code %d", c)
	}
	out, _, c := run("--kubeconfig", "x", "--request-timeout=20s", "get", "pods", "-n", "shop", "-o", "json")
	var l struct{ Items []map[string]any }
	if c != 0 || json.Unmarshal([]byte(out), &l) != nil || len(l.Items) != 2 {
		t.Fatalf("namespace filter: code %d %q", c, out)
	}
	out, _, c = run("get", "pods", "-A", "-o", "json")
	if c != 0 || json.Unmarshal([]byte(out), &l) != nil || len(l.Items) != 3 {
		t.Fatalf("-A returns all: %q", out)
	}
	out, _, c = run("get", "nodes", "-n", "shop", "-o", "json") // cluster-scoped: -n is ignored
	if c != 0 || json.Unmarshal([]byte(out), &l) != nil || len(l.Items) != 1 {
		t.Fatalf("cluster-scoped ignores -n: %q", out)
	}
	if _, e, c := run("get", "secrets", "-A", "-o", "json"); c == 0 || !strings.Contains(e, "not in the snapshot") {
		t.Errorf("a kind that was not frozen is an error: %d %q", c, e)
	}
	if _, e, c := run("delete", "pod", "web-1"); c == 0 || !strings.Contains(e, "read-only snapshot") {
		t.Errorf("a replay never writes: %d %q", c, e)
	}
}

func TestFakeKubectlLogs(t *testing.T) {
	snap := testSnapshot(t)
	var o, e bytes.Buffer
	if c := fakeKubectl(snap, []string{"logs", "-n", "shop", "web-1", "-c", "web", "--tail=2"}, &o, &e); c != 0 || o.String() != "l3\nl4\n" {
		t.Fatalf("tail: %d %q %q", c, o.String(), e.String())
	}
	o.Reset()
	if c := fakeKubectl(snap, []string{"logs", "-n", "shop", "web-1", "-c", "web", "--tail=50", "--previous"}, &o, &e); c != 0 || o.String() != "old1\nold2\n" {
		t.Fatalf("previous: %d %q", c, o.String())
	}
	if c := fakeKubectl(snap, []string{"logs", "-n", "shop", "web-1", "-c", "nope"}, &o, &e); c == 0 {
		t.Error("a log that was not frozen is an error")
	}
}

func TestFakePsqlAnswersTheFixedQueriesAndRefusesFreeOnes(t *testing.T) {
	snap := testSnapshot(t)
	var o, e bytes.Buffer
	if c := fakePsql(snap, []string{"-U", "app", "-d", "app", "-X", "-A", "-t", "-F", "|", "-c", pgobserve.Queries["blocking"]}, &o, &e); c != 0 || !strings.Contains(o.String(), "idle in transaction") {
		t.Fatalf("fixed query: %d %q %q", c, o.String(), e.String())
	}
	if c := fakePsql(snap, []string{"-c", "select count(*) from orders"}, &o, &e); c == 0 || !strings.Contains(e.String(), "replay gap") {
		t.Errorf("a free statement says it is a replay gap: %d %q", c, e.String())
	}
	if c := fakePsql(snap, []string{"-c", pgobserve.Queries["activity"]}, &o, &e); c == 0 {
		t.Error("a fixed query with no frozen result is an error")
	}
}

// The sources of the AI read through these fakes: the kubeobj Kubectl runs the wrapper like the real kubectl.
func TestKubeobjThroughTheFakeBinary(t *testing.T) {
	snap := testSnapshot(t)
	self, err := os.Executable()
	if err != nil {
		t.Skip("no executable")
	}
	kc, _, err := writeFakeBins(t.TempDir(), self, snap)
	must(t, err)
	if b, _ := os.ReadFile(kc); !strings.Contains(string(b), "fakekubectl") {
		t.Fatalf("wrapper: %s", b)
	}
	_ = kubeobj.Kubectl{} // the type the sources use; its Bin is this wrapper in a replay
}

func TestReplayConfigRoutesTheSourcesToTheFakes(t *testing.T) {
	dir := t.TempDir()
	tpl := filepath.Join(dir, "tpl.yaml")
	must(t, os.WriteFile(tpl, []byte("logs: {kubeconfig: \"@W@/kubeconfig\"}\nkube_objects: {kubeconfig: \"@W@/kubeconfig\", broad: true}\n"+
		"db_observe: {command: [kubectl, exec], free_sql: true}\nexternal_actors: {kubeconfig: \"@W@/kubeconfig\", kinds: [a.b.c]}\nkube_state: {kubeconfig: x}\nintake: {x: 1}\n"), 0o644))
	rp := &replayer{config: tpl, bin: dir, zoo: dir, repo: dir, proms: map[string]string{}}
	run := t.TempDir()
	p, err := rp.renderConfig(run, 9090, false, lane{}, testSnapshot(t))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	s := string(b)
	for _, want := range []string{"kube_objects:", "db_observe:", "external_actors:", "logs:", "fakebin/kubectl", "fakebin/psql"} {
		if !strings.Contains(s, want) {
			t.Errorf("with a snapshot the config keeps %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "kube_state") {
		t.Error("kube_state answers the live API and stays dropped")
	}
	run2 := t.TempDir()
	p2, err := rp.renderConfig(run2, 9090, false, lane{}, "")
	if err != nil {
		t.Fatal(err)
	}
	b2, _ := os.ReadFile(p2)
	for _, gone := range []string{"kube_objects", "db_observe", "external_actors", "logs"} {
		if strings.Contains(string(b2), gone+":") {
			t.Errorf("without a snapshot %q is dropped (no live cluster in a replay):\n%s", gone, b2)
		}
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
