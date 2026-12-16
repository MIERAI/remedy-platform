package nodecomponents

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
)

const running = `Service: x
     Loaded: loaded (/etc/systemd/system/x.service; enabled)
     Active: active (running) since Tue 2025-12-02 14:30:26 CST; 6h ago
   Main PID: 2568 (x)

Dec 02 14:30:27 n1 x[2568]: started
`

const dead = `Service: x
     Loaded: loaded (/etc/systemd/system/x.service; enabled)
     Active: inactive (dead) since Tue 2025-12-02 20:58:25 CST; 2min 20s ago

Dec 02 20:58:25 n1 x[1]: line one
Dec 02 20:58:25 n1 x[1]: line two
Dec 02 20:58:25 n1 systemd[1]: x.service: Deactivated successfully.
Dec 02 20:58:25 n1 systemd[1]: Stopped X.
`

type fake struct {
	nodes  []Node
	err    error
	status map[string]string // node/component → text; missing → error
	asked  []string
}

func (f *fake) Nodes(context.Context) ([]Node, error) { return f.nodes, f.err }
func (f *fake) ComponentStatus(_ context.Context, n, c string) (string, error) {
	f.asked = append(f.asked, n+"/"+c)
	if t, ok := f.status[n+"/"+c]; ok {
		return t, nil
	}
	return "", errors.New("not reachable")
}

func TestParseStatus(t *testing.T) {
	st := ParseStatus("n1", "x", running)
	if !st.Known || !st.Running || since(st.Active) != "6h ago" {
		t.Fatalf("running: %+v", st)
	}
	st = ParseStatus("n1", "x", dead)
	if !st.Known || st.Running || !strings.HasPrefix(st.Active, "inactive (dead)") || len(st.Log) != maxLogLines || !strings.Contains(st.Log[2], "Stopped X.") {
		t.Fatalf("dead: %+v", st)
	}
	st = ParseStatus("n1", "x", "Error: not available")
	if st.Known || st.Err != "Error: not available" {
		t.Fatalf("unknown: %+v", st)
	}
}

func TestDocument(t *testing.T) {
	f := &fake{
		nodes: []Node{{Name: "cp", Status: "Ready", Roles: "control-plane"}, {Name: "w1", Status: "NotReady", Roles: "<none>"}},
		status: map[string]string{
			"cp/sched": running, "cp/kubelet": running,
			"w1/kubelet": dead,
		},
	}
	p := &Provider{R: f, NodeComponents: []string{"kubelet"}, ControlPlaneComponents: []string{"sched", "api"}}
	doc := p.Document(context.Background())
	for _, want := range []string{
		Lead,
		"NOT RUNNING: kubelet on node w1 — Active: inactive (dead)",
		"Stopped X.",
		"cp [control-plane, node status Ready]: sched running (started 6h ago); api unknown; kubelet running",
		"w1 [worker, node status NotReady]: kubelet NOT RUNNING",
		"api on node cp: state could not be read (not reachable); unknown is not the same as healthy",
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("doc lacks %q:\n%s", want, doc)
		}
	}
	// control-plane components are read on control-plane nodes only
	for _, a := range f.asked {
		if strings.HasPrefix(a, "w1/sched") || strings.HasPrefix(a, "w1/api") {
			t.Errorf("asked %s on a worker", a)
		}
	}
}

// Without a node carrying a control-plane role, control-plane components are read on every node.
func TestDocumentNoControlPlaneRole(t *testing.T) {
	f := &fake{nodes: []Node{{Name: "a"}, {Name: "b"}}, status: map[string]string{"a/s": running, "b/s": running, "a/k": running, "b/k": running}}
	doc := (&Provider{R: f, NodeComponents: []string{"k"}, ControlPlaneComponents: []string{"s"}}).Document(context.Background())
	if !strings.Contains(doc, "not running: none of the components read") || strings.Count(doc, "s running") != 2 {
		t.Fatalf("doc:\n%s", doc)
	}
}

func TestDocumentNodesUnreadable(t *testing.T) {
	doc := (&Provider{R: &fake{err: errors.New("boom")}}).Document(context.Background())
	if !strings.Contains(doc, "nodes could not be listed (boom)") || !strings.Contains(doc, "not the same as healthy") {
		t.Fatalf("doc:\n%s", doc)
	}
	if (&Provider{}).Document(context.Background()) != "" {
		t.Fatal("no reader must give no document")
	}
}

func TestEnrich(t *testing.T) {
	f := &fake{nodes: []Node{{Name: "a", Roles: "master"}}, status: map[string]string{}}
	s := contract.Symptom{Annotations: map[string]string{"k": "v"}}
	if err := (&Provider{R: f}).Enrich(context.Background(), &s); err != nil {
		t.Fatal(err)
	}
	if s.Annotations["k"] != "v" || !strings.HasPrefix(s.Annotations[Annotation], Lead) {
		t.Fatalf("annotations %v", s.Annotations)
	}
	// defaults: control-plane + node components on a master node
	if len(f.asked) != len(DefaultControlPlaneComponents)+len(DefaultNodeComponents) {
		t.Fatalf("asked %v", f.asked)
	}
}

func TestControlPlaneRoles(t *testing.T) {
	for roles, want := range map[string]bool{"master": true, "control-plane,master": true, "Control-Plane": true, "node": false, "<none>": false, "": false} {
		if (Node{Roles: roles}).ControlPlane() != want {
			t.Errorf("%q", roles)
		}
	}
}
