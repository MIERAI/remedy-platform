package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/source/pgobserve"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

var fixedNow = time.Date(2026, 12, 12, 3, 0, 0, 0, time.UTC)

// scriptedKubectl: what the "cluster" answers while a snapshot is taken.
func scriptedKubectl(ctx context.Context, args ...string) (string, error) {
	line := strings.Join(args, " ")
	switch {
	case line == "get pods -A -o json":
		return `{"apiVersion":"v1","kind":"List","items":[` +
			`{"metadata":{"name":"web-1","namespace":"shop","uid":"uid-web-1"},"spec":{"containers":[{"name":"web"}]},"status":{"containerStatuses":[{"name":"web","containerID":"containerd://abc","restartCount":2}]}},` +
			`{"metadata":{"name":"other","namespace":"elsewhere","uid":"uid-o"},"spec":{"containers":[{"name":"x"}]}}]}`, nil
	case line == "get nodes -A -o json":
		return `{"apiVersion":"v1","kind":"List","items":[{"metadata":{"name":"node-1"}}]}`, nil
	case line == "get endpoints -A -o json": // kubectl prints a deprecation warning before the JSON
		return "Warning: v1 Endpoints is deprecated in v1.33+; use discovery.k8s.io/v1 EndpointSlice\n" + `{"apiVersion":"v1","kind":"List","items":[{"metadata":{"name":"api","namespace":"shop"}}]}`, nil
	case strings.HasPrefix(line, "get podchaos.chaos-mesh.org"):
		return "", fmt.Errorf(`error: the server doesn't have a resource type "podchaos"`)
	case strings.HasPrefix(line, "get networkchaos.chaos-mesh.org"):
		return "", fmt.Errorf(`Error from server (Forbidden): networkchaos.chaos-mesh.org is forbidden`)
	case strings.HasPrefix(line, "get stresschaos.chaos-mesh.org"):
		return "", fmt.Errorf("error: timed out waiting for the condition")
	case strings.HasPrefix(line, "get "):
		return `{"apiVersion":"v1","kind":"List","items":[]}`, nil
	case line == "logs -n shop web-1 -c web --tail=200":
		return "l1\nl2\nl3\nl4\n", nil
	case strings.HasPrefix(line, "logs -n shop web-1 -c web") && strings.HasSuffix(line, "--previous"):
		return "", fmt.Errorf(`Error from server (BadRequest): previous terminated container "web" in pod "web-1" not found`)
	case strings.Contains(line, "exec deploy/postgres"):
		switch {
		case strings.Contains(line, "pg_blocking_pids"):
			return "41|40|idle in transaction|312|290|alter table|select 1\n", nil
		case strings.Contains(line, "idle in transaction%"):
			return "", fmt.Errorf("signal: killed")
		default:
			return "", nil
		}
	}
	return "", fmt.Errorf("unscripted: %s", line)
}

func takeTestSnapshot(t *testing.T, cfg string) (string, *SnapManifest) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "snapshot")
	m, err := takeSnapshotTo(context.Background(), root, snapInput{Scenario: "sc", Namespace: "shop", Kubectl: scriptedKubectl,
		Now: func() time.Time { return fixedNow }, ConfigPath: cfg, InjectedAt: fixedNow.Add(-5 * time.Minute), FirstAlertAt: fixedNow.Add(-2 * time.Minute)})
	must(t, err)
	return root, m
}

func TestSnapshotManifestKeepsStatusesTimesAndOriginalErrors(t *testing.T) {
	root, m := takeTestSnapshot(t, "")
	by := map[string]SnapItem{}
	for _, it := range m.Items {
		by[it.ID] = it
	}
	want := map[string]string{"kube/pods": stOK, "kube/deployments": stEmpty, "kube/podchaos.chaos-mesh.org": stAbsentKind,
		"kube/networkchaos.chaos-mesh.org": stDenied, "kube/stresschaos.chaos-mesh.org": stTimeout,
		"logs/shop/web-1/web": stOK, "logs/shop/web-1/web.prev": stError, "pg/blocking": stOK, "pg/activity": stEmpty, "pg/idle_in_tx": stTimeout}
	for id, st := range want {
		if got := by[id].Status; got != st {
			t.Errorf("%s: status %q, want %q", id, got, st)
		}
	}
	if !strings.Contains(by["logs/shop/web-1/web.prev"].OriginalError, "previous terminated container") || by["kube/podchaos.chaos-mesh.org"].OriginalError == "" {
		t.Error("the original error text is kept (a replay says the same)")
	}
	lg := by["logs/shop/web-1/web"]
	if lg.PodUID != "uid-web-1" || lg.ContainerID != "containerd://abc" || lg.Restarts != 2 || lg.Previous || lg.Lines != 4 || lg.Truncated {
		t.Errorf("a log is tied to its pod instance: %+v", lg)
	}
	if by["pg/blocking"].QuerySHA256 != sha([]byte(pgobserve.Queries["blocking"])) {
		t.Error("a database result is tied to its query definition")
	}
	for _, it := range m.Items {
		if it.FinishedAt.Before(it.StartedAt) {
			t.Errorf("%s: finished before it started", it.ID)
		}
	}
	if !m.ReferenceTime.Equal(m.CollectionStartedAt) || !m.DiagnosisNotBefore.Equal(m.CollectionFinishedAt) || m.FirstAlertAt.IsZero() || m.InjectedAt.IsZero() {
		t.Errorf("the times are kept apart: %+v", m)
	}
	if m.Validity.Complete || m.Validity.ScenarioStatus != "unknown" {
		t.Errorf("a denied and a timed-out kind make the collection incomplete; the question's validity is not decided here: %+v", m.Validity)
	}
	if !strings.Contains(strings.Join(m.Validity.Failures, ";"), "kube/networkchaos.chaos-mesh.org: denied") {
		t.Errorf("failures: %v", m.Validity.Failures)
	}
	ep := by["kube/endpoints"]
	if ep.Status != stOK || !strings.Contains(ep.Warnings, "deprecated") {
		t.Errorf("a warning before the JSON is recorded and the answer is still frozen: %+v", ep)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "kube", "endpoints.json")); !strings.HasPrefix(string(b), "{") {
		t.Errorf("the frozen file is clean JSON: %.40q", b)
	}
	for _, id := range []string{"kube/nodes", "kube/pods"} {
		if by[id].SHA256 == "" || by[id].File == "" {
			t.Errorf("%s has a file and a hash", id)
		}
	}
}

func TestSnapshotIsContentAddressedAndTamperEvident(t *testing.T) {
	root1, m1 := takeTestSnapshot(t, "")
	_, m2 := takeTestSnapshot(t, "")
	if m1.SnapshotID == "" || m1.SnapshotID != m2.SnapshotID {
		t.Fatalf("the same content gives the same id: %s %s", m1.SnapshotID, m2.SnapshotID)
	}
	if _, err := verifySnapshot(root1); err != nil {
		t.Fatalf("a fresh snapshot verifies: %v", err)
	}
	if st, err := os.Stat(filepath.Join(root1, "kube", "pods.json")); err != nil || st.Mode().Perm()&0o222 != 0 {
		t.Error("files are sealed read-only (a convenience; the guarantee is the hash)")
	}
	// a changed file
	p := filepath.Join(root1, "kube", "pods.json")
	must(t, os.Chmod(p, 0o644))
	b, _ := os.ReadFile(p)
	must(t, os.WriteFile(p, append(b, ' '), 0o644))
	if _, err := verifySnapshot(root1); err == nil || !strings.Contains(err.Error(), "content hash") {
		t.Errorf("a changed file is refused: %v", err)
	}
	// a changed manifest
	root2, _ := takeTestSnapshot(t, "")
	mp := filepath.Join(root2, "manifest.json")
	must(t, os.Chmod(mp, 0o644))
	mb, _ := os.ReadFile(mp)
	must(t, os.WriteFile(mp, []byte(strings.Replace(string(mb), `"status": "empty"`, `"status": "ok"`, 1)), 0o644))
	if _, err := verifySnapshot(root2); err == nil || !strings.Contains(err.Error(), "does not match the manifest content") {
		t.Errorf("a changed manifest is a different snapshot: %v", err)
	}
	// different evidence is a different snapshot
	other := filepath.Join(t.TempDir(), "snapshot")
	m3, err := takeSnapshotTo(context.Background(), other, snapInput{Scenario: "sc", Namespace: "shop", Now: func() time.Time { return fixedNow },
		Kubectl: func(ctx context.Context, a ...string) (string, error) {
			out, err := scriptedKubectl(ctx, a...)
			return strings.ReplaceAll(out, "node-1", "node-2"), err
		}})
	must(t, err)
	if m3.SnapshotID == m1.SnapshotID {
		t.Error("different content must be a different id")
	}
}

func runFake(t *testing.T, snap string, kube bool, args ...string) (string, string, int) {
	t.Helper()
	var o, e bytes.Buffer
	var c int
	if kube {
		c = fakeKubectl(snap, args, &o, &e)
	} else {
		c = fakePsql(snap, args, &o, &e)
	}
	return o.String(), e.String(), c
}

func TestFakeKubectlSemantics(t *testing.T) {
	snap, _ := takeTestSnapshot(t, "")
	var l struct{ Items []map[string]any }
	out, _, c := runFake(t, snap, true, "--kubeconfig", "x", "--request-timeout", "20s", "get", "pods", "-n", "shop", "-o", "json")
	if c != 0 || json.Unmarshal([]byte(out), &l) != nil || len(l.Items) != 1 {
		t.Fatalf("namespace filter (two-word request timeout ignored): code %d %q", c, out)
	}
	if out, _, c = runFake(t, snap, true, "get", "pods", "-A", "-o", "json"); c != 0 || json.Unmarshal([]byte(out), &l) != nil || len(l.Items) != 2 {
		t.Fatalf("-A returns all: %q", out)
	}
	if out, _, c = runFake(t, snap, true, "get", "nodes", "-n", "shop", "-o", "json"); c != 0 || json.Unmarshal([]byte(out), &l) != nil || len(l.Items) != 1 {
		t.Fatalf("a cluster-scoped kind ignores -n: %q", out)
	}
	if out, _, c = runFake(t, snap, true, "get", "deployments", "-n", "shop", "-o", "json"); c != 0 || json.Unmarshal([]byte(out), &l) != nil || len(l.Items) != 0 {
		t.Fatalf("empty is a success with an empty list: %d %q", c, out)
	}
	if _, e, c := runFake(t, snap, true, "get", "podchaos.chaos-mesh.org", "-A", "-o", "json"); c == 0 || !strings.Contains(e, "doesn't have a resource type") {
		t.Errorf("absent-kind says what the cluster said: %d %q", c, e)
	}
	if _, e, c := runFake(t, snap, true, "get", "networkchaos.chaos-mesh.org", "-A", "-o", "json"); c == 0 || !strings.Contains(e, "Forbidden") || strings.Contains(e, "ReplayError") {
		t.Errorf("denied reproduces the ORIGINAL error, not a replay error: %d %q", c, e)
	}
	if _, e, c := runFake(t, snap, true, "get", "stresschaos.chaos-mesh.org", "-A", "-o", "json"); c == 0 || !strings.Contains(e, "timed out") {
		t.Errorf("timeout reproduces the original error: %d %q", c, e)
	}
	if _, e, c := runFake(t, snap, true, "get", "secrets", "-A", "-o", "json"); c == 0 || !strings.Contains(e, "ReplayError") || !strings.Contains(e, "not in this snapshot") {
		t.Errorf("a kind that was never collected is a ReplayError, never an empty answer: %d %q", c, e)
	}
	for _, args := range [][]string{{"describe", "pod", "web-1"}, {"exec", "web-1", "--", "ls"}, {"get", "pods", "-o", "yaml"}, {"get", "pods", "web-1"}, {"get", "pods", "--watch"}, {"delete", "pod", "web-1"}} {
		if _, e, c := runFake(t, snap, true, args...); c == 0 || !strings.Contains(e, "ReplayUnsupportedOperation") {
			t.Errorf("%v must fail as unsupported, not return empty: %d %q", args, c, e)
		}
	}
}

func TestFakeLogsAndPsqlSemantics(t *testing.T) {
	snap, _ := takeTestSnapshot(t, "")
	if o, _, c := runFake(t, snap, true, "logs", "-n", "shop", "web-1", "-c", "web", "--tail=2"); c != 0 || o != "l3\nl4\n" {
		t.Fatalf("tail: %d %q", c, o)
	}
	if _, e, c := runFake(t, snap, true, "logs", "-n", "shop", "web-1", "-c", "web", "--previous"); c == 0 || !strings.Contains(e, "previous terminated container") {
		t.Errorf("a previous log that did not exist live says what live said: %d %q", c, e)
	}
	if _, e, c := runFake(t, snap, true, "logs", "-n", "shop", "web-1", "-c", "web", "-f"); c == 0 || !strings.Contains(e, "ReplayUnsupportedOperation") {
		t.Errorf("following logs is unsupported: %q", e)
	}
	args := func(sql string) []string {
		return []string{"-U", "app", "-d", "app", "-X", "-A", "-t", "-F", "|", "-c", sql}
	}
	if o, _, c := runFake(t, snap, false, args(pgobserve.Queries["blocking"])...); c != 0 || !strings.Contains(o, "idle in transaction") {
		t.Fatalf("fixed query: %d %q", c, o)
	}
	if o, e, c := runFake(t, snap, false, args(pgobserve.Queries["activity"])...); c != 0 || o != "" || e != "" {
		t.Errorf("a successful empty result is empty and a success: %d %q %q", c, o, e)
	}
	if _, e, c := runFake(t, snap, false, args(pgobserve.Queries["idle_in_tx"])...); c == 0 || !strings.Contains(e, "killed") || strings.Contains(e, "ReplayError") {
		t.Errorf("a timed-out query says what it said live: %d %q", c, e)
	}
	if _, e, c := runFake(t, snap, false, args("select count(*) from orders")...); c == 0 || !strings.Contains(e, "ReplayUnsupportedOperation") {
		t.Errorf("a free statement is unsupported, never guessed: %d %q", c, e)
	}
}

func TestReplayErrorIsNotDisguisedAsAClusterError(t *testing.T) {
	snap, _ := takeTestSnapshot(t, "")
	p := filepath.Join(snap, "kube", "nodes.json")
	must(t, os.Chmod(p, 0o644))
	must(t, os.WriteFile(p, []byte(`{"items":[]}`), 0o644))
	_, e, c := runFake(t, snap, true, "get", "nodes", "-A", "-o", "json")
	if c == 0 || !strings.HasPrefix(e, "ReplayError:") || !strings.Contains(e, "content hash") {
		t.Errorf("a damaged frozen file is the replay's own fault: %d %q", c, e)
	}
	// a result frozen for another version of a fixed query is refused too
	snap2, m := takeTestSnapshot(t, "")
	for i := range m.Items {
		if m.Items[i].ID == "pg/blocking" {
			m.Items[i].QuerySHA256 = "00"
		}
	}
	m.SnapshotID = snapshotID(m)
	b, _ := json.MarshalIndent(m, "", " ")
	mp := filepath.Join(snap2, "manifest.json")
	must(t, os.Chmod(mp, 0o644))
	must(t, os.WriteFile(mp, b, 0o644))
	if _, e, c := runFake(t, snap2, false, "-c", pgobserve.Queries["blocking"]); c == 0 || !strings.Contains(e, "another version of the query") {
		t.Errorf("a changed query definition: %d %q", c, e)
	}
}

func TestVisibilityRecordedWithoutPathsAndReplayAppliesItExactly(t *testing.T) {
	dir := t.TempDir()
	live := filepath.Join(dir, "live.yaml")
	must(t, os.WriteFile(live, []byte("ai: {samples: 1, max_turns: 10, max_queries: 16, challenge: revise, model: secret-model-path}\n"+
		"logs: {kubeconfig: /p/kubeconfig}\nkube_objects: {kubeconfig: /p/kubeconfig}\n"+ // restricted: no broad / raw
		"db_observe: {command: [kubectl, exec, -n, shop]}\n"), 0o644))
	snap, m := takeTestSnapshot(t, live)
	if m.ConfigSHA256 == "" || m.Visibility["kube_objects"] == nil || m.Visibility["external_actors"] != nil {
		t.Fatalf("visibility: %+v", m.Visibility)
	}
	vb, _ := json.Marshal(m.Visibility)
	if strings.Contains(string(vb), "/p/kubeconfig") || strings.Contains(string(vb), "kubectl") || strings.Contains(string(vb), "secret-model-path") {
		t.Errorf("no paths or credentials in the visibility: %s", vb)
	}
	tpl := filepath.Join(dir, "tpl.yaml")
	must(t, os.WriteFile(tpl, []byte("logs: {kubeconfig: \"@W@/k\"}\nkube_objects: {kubeconfig: \"@W@/k\", broad: true, raw: true}\n"+
		"db_observe: {command: [kubectl], free_sql: true, raw: true}\nexternal_actors: {kubeconfig: \"@W@/k\", kinds: [a.b.c]}\nkube_state: {kubeconfig: x}\nintake: {x: 1}\n"), 0o644))
	rp := &replayer{config: tpl, bin: dir, zoo: dir, repo: dir, proms: map[string]string{}}
	p, err := rp.renderConfig(t.TempDir(), 9090, false, lane{}, snap)
	must(t, err)
	b, _ := os.ReadFile(p)
	s := string(b)
	if strings.Contains(s, "external_actors") || strings.Contains(s, "kube_state") {
		t.Errorf("a source that was off live is off in the replay (even if the template has it):\n%s", s)
	}
	if strings.Contains(s, "broad") || strings.Contains(s, "free_sql") || strings.Contains(s, "raw: true") {
		t.Errorf("the replay never gives more permission than the live run had:\n%s", s)
	}
	for _, want := range []string{"kube_objects:", "db_observe:", "logs:", "fakebin/kubectl", "fakebin/psql"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q:\n%s", want, s)
		}
	}
	// without a snapshot the live-cluster sections are dropped
	p2, err := rp.renderConfig(t.TempDir(), 9090, false, lane{}, "")
	must(t, err)
	b2, _ := os.ReadFile(p2)
	for _, gone := range []string{"kube_objects", "db_observe", "external_actors", "logs"} {
		if strings.Contains(string(b2), gone+":") {
			t.Errorf("without a snapshot %q is dropped:\n%s", gone, b2)
		}
	}
}

func TestObservedTraceFromAIRunRecords(t *testing.T) {
	dir := t.TempDir()
	runs := filepath.Join(dir, "state", "ai-runs")
	must(t, os.MkdirAll(runs, 0o755))
	rec := map[string]any{"transcript": []map[string]any{
		{"reply": `{"action":"query","queries":[{"source":"prometheus","expr":"up"},{"source":"kube","expr":"kube:shop/pods:list","at":"start"}]}`,
			"feedback": []string{"up → value=1", "kube:shop/pods:list → error: kube: kind not readable", "[platform] only 4 queries per turn"}},
		{"reply": `{"action":"query","source":"pg","expr":"pg:blocking"}`, "feedback": []string{"pg:blocking → value=1 text=41|40"}},
		{"reply": `{"action":"conclude"}`, "feedback": nil},
	}}
	b, _ := json.Marshal(rec)
	must(t, os.WriteFile(filepath.Join(runs, "sym-1.json"), b, 0o644))
	tr := observedTrace(dir, "sc", "run1")
	if tr == nil || len(tr.Calls) != 3 || tr.SHA256 == "" {
		t.Fatalf("%+v", tr)
	}
	c := tr.Calls
	if c[0].Tool != "prometheus" || c[0].Result != "value=1" || c[0].IsError || c[0].ResultSHA256 != sha([]byte("value=1")) {
		t.Errorf("call 0: %+v", c[0])
	}
	if c[1].Tool != "kube" || !c[1].IsError || c[1].At != "start" || c[1].ArgsNormalized != "kube:shop/pods:list" {
		t.Errorf("call 1: %+v", c[1])
	}
	if c[2].Tool != "pg" || c[2].Turn != 2 || !strings.Contains(c[2].Result, "41|40") {
		t.Errorf("call 2 (a single expr): %+v", c[2])
	}
	if observedTrace(t.TempDir(), "sc", "r") != nil {
		t.Error("no AI run records, no trace")
	}
}

func TestFakeBinariesAreWrappersOfThisBinary(t *testing.T) {
	snap, _ := takeTestSnapshot(t, "")
	kc, ps, err := writeFakeBins(t.TempDir(), "/x/runner", snap)
	must(t, err)
	for _, p := range []string{kc, ps} {
		b, _ := os.ReadFile(p)
		if !strings.Contains(string(b), `"/x/runner"`) || !strings.Contains(string(b), snap) {
			t.Errorf("wrapper %s: %s", p, b)
		}
	}
}

var _ sync.Mutex // the scripted cluster is concurrent-safe (it keeps no state)
