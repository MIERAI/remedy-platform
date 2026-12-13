package main

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestTransientErr(t *testing.T) {
	for _, s := range []string{
		"kubectl -n x delete Job j: exit status 1: Unable to connect to the server: read tcp 127.0.0.1:1->127.0.0.1:2: read: connection reset by peer",
		"exit status 1: Warning: deleting cluster-scoped resources\nUnable to connect to the server: EOF",
		"error: error reading from error stream: next reader: websocket: close 1006 (abnormal closure): unexpected EOF",
		"Error from server (ServiceUnavailable): the server is currently unable to handle the request",
		"dial tcp 127.0.0.1:6443: connect: connection refused",
	} {
		if !transientErr(errors.New(s)) {
			t.Errorf("not transient: %q", s)
		}
	}
	for _, s := range []string{
		`Error from server (AlreadyExists): error when creating "STDIN": pods "p" already exists`,
		`Error from server (NotFound): jobs.batch "j" not found`,
		`Error from server (Forbidden): namespaces "x" is forbidden`,
	} {
		if transientErr(errors.New(s)) {
			t.Errorf("transient: %q", s)
		}
	}
	if transientErr(nil) {
		t.Error("nil is transient")
	}
}

func TestRetryTransient(t *testing.T) {
	waits := []time.Duration{1, 2, 3}
	var slept []time.Duration
	sleep := func(d time.Duration) { slept = append(slept, d) }
	n := 0
	err := retryTransient(context.Background(), waits, sleep, func() error {
		n++
		if n < 3 {
			return errors.New("Unable to connect to the server: EOF")
		}
		return nil
	})
	if err != nil || n != 3 || len(slept) != 2 {
		t.Fatalf("err %v, calls %d, sleeps %v", err, n, slept)
	}
	n, slept = 0, nil
	err = retryTransient(context.Background(), waits, sleep, func() error { n++; return errors.New("AlreadyExists") })
	if err == nil || n != 1 || len(slept) != 0 {
		t.Fatalf("a non-transient error is retried: calls %d", n)
	}
	n = 0
	err = retryTransient(context.Background(), waits, sleep, func() error { n++; return errors.New("connection refused") })
	if err == nil || n != 4 {
		t.Fatalf("gives up after the waits: calls %d err %v", n, err)
	}
}

func TestDeleteArgsRendered(t *testing.T) {
	r := &runner{ns: "storefront-zoob", tag: "v1"}
	d := r.renderDelete(DeleteStep{Kind: "Pod", Name: "helper-@NS@", Namespace: "kube-system"})
	if d.Name != "helper-storefront-zoob" {
		t.Fatalf("name not rendered: %q", d.Name)
	}
	if got, want := deleteArgs(d, r.ns, false), []string{"-n", "kube-system", "delete", "Pod", "helper-storefront-zoob", "--ignore-not-found", "--wait=false"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
	// no namespace: the lane's
	if got := deleteArgs(DeleteStep{Kind: "Job", Name: "j"}, r.ns, false); got[1] != "storefront-zoob" {
		t.Fatalf("got %v", got)
	}
	// cluster-scoped: no -n (kubectl warns, the warning went into the error text); the sweep waits
	got := deleteArgs(DeleteStep{Kind: "Namespace", Name: "x", Namespace: "y"}, r.ns, true)
	if want := []string{"delete", "Namespace", "x", "--ignore-not-found", "--wait=true", "--timeout=120s"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
	for _, k := range []string{"ns", "ClusterRole", "customresourcedefinitions.apiextensions.k8s.io", "PersistentVolume"} {
		if !clusterScoped(k) {
			t.Errorf("%s: not cluster-scoped", k)
		}
	}
	for _, k := range []string{"Pod", "Job", "ConfigMap", "NetworkChaos"} {
		if clusterScoped(k) {
			t.Errorf("%s: cluster-scoped", k)
		}
	}
}

func scen(id string, cleanup ...Step) *Scenario { return &Scenario{ID: id, Cleanup: cleanup} }

func TestLeaseLifecycle(t *testing.T) {
	work := t.TempDir()
	r := &runner{ns: "storefront-zoo", work: work}
	s := scen("s1",
		Step{Kubectl: []string{"rollout", "restart", "deploy/web"}},
		Step{Delete: &DeleteStep{Kind: "Job", Name: "fill", Namespace: "extra"}},
		Step{Delete: &DeleteStep{Kind: "Namespace", Name: "extra"}},
		Step{Delete: &DeleteStep{Kind: "Pod", Name: "h-@NS@", Namespace: "kube-system"}})
	r.beginFault(s)
	path := leasePath(r.leaseDir(), r.ns)
	ls := readLeases(path)
	if len(ls) != 1 || len(ls[0].Deletes) != 3 || ls[0].Deletes[2].Name != "h-storefront-zoo" || ls[0].Lane != "storefront-zoo" {
		t.Fatalf("lease: %+v", ls)
	}
	if _, busy := activeLanes[r.ns]; !busy {
		t.Fatal("lane not marked busy")
	}
	residueMu.Lock()
	if p := r.pendingLeases(); len(p) != 0 {
		t.Fatalf("a busy lane's lease is free to sweep: %v", p)
	}
	residueMu.Unlock()
	r.endFault(s, false) // the cleanup failed: the lease stays, the lane is free
	residueMu.Lock()
	if p := r.pendingLeases(); !reflect.DeepEqual(p, []string{"storefront-zoo"}) {
		t.Fatalf("pending %v", p)
	}
	residueMu.Unlock()
	r.beginFault(s) // the same scenario again: one lease, not two
	if ls := readLeases(path); len(ls) != 1 {
		t.Fatalf("leases %d", len(ls))
	}
	r.endFault(s, true)
	if ls := readLeases(path); ls != nil {
		t.Fatalf("lease not dropped: %+v", ls)
	}
	// a scenario without delete steps leaves no file but still marks the lane
	r.beginFault(scen("s2", Step{Kubectl: []string{"get", "pods"}}))
	if ls, _ := filepath.Glob(filepath.Join(r.leaseDir(), "*.json")); len(ls) != 0 {
		t.Fatalf("files %v", ls)
	}
	r.endFault(scen("s2"), true)
	if len(activeLanes) != 0 {
		t.Fatalf("active %v", activeLanes)
	}
}

func TestSweepResidue(t *testing.T) {
	dir := t.TempDir()
	a := cleanupLease{Lane: "storefront-zoo", Scenario: "fill-node", Deletes: []DeleteStep{
		{Kind: "Job", Name: "fill", Namespace: "extra"}, {Kind: "Namespace", Name: "extra"}}}
	b := cleanupLease{Lane: "storefront-zoob", Scenario: "helper", Deletes: []DeleteStep{{Kind: "Pod", Name: "h-storefront-zoob", Namespace: "kube-system"}}}
	if err := putLease(leasePath(dir, a.Lane), a); err != nil {
		t.Fatal(err)
	}
	if err := putLease(leasePath(dir, b.Lane), b); err != nil {
		t.Fatal(err)
	}
	var ran []string
	down := 2 // the API server answers again after two transport errors
	del := func(args []string) error {
		if down > 0 {
			down--
			return errors.New("Unable to connect to the server: EOF")
		}
		ran = append(ran, strings.Join(args, " "))
		return nil
	}
	busy := func(l string) bool { return l == "storefront-zoob" } // lane zoob runs a scenario: its lease is not touched
	did := sweepResidue(context.Background(), dir, busy, del, func(time.Duration) {})
	want := []string{"-n extra delete Job fill --ignore-not-found --wait=true --timeout=120s",
		"delete Namespace extra --ignore-not-found --wait=true --timeout=120s"}
	if !reflect.DeepEqual(ran, want) {
		t.Fatalf("ran %v", ran)
	}
	if len(did) != 2 || readLeases(leasePath(dir, a.Lane)) != nil {
		t.Fatalf("did %v, lease left %+v", did, readLeases(leasePath(dir, a.Lane)))
	}
	if ls := readLeases(leasePath(dir, b.Lane)); len(ls) != 1 {
		t.Fatalf("busy lane's lease touched: %+v", ls)
	}
	// the lane is free now, but the deletes keep failing: kept with a count, given up after sweepMaxAttempts
	fail := func([]string) error { return errors.New(`Error from server (Forbidden): pods "h" is forbidden`) }
	free := func(string) bool { return false }
	for i := 1; i < sweepMaxAttempts; i++ {
		sweepResidue(context.Background(), dir, free, fail, func(time.Duration) {})
		ls := readLeases(leasePath(dir, b.Lane))
		if len(ls) != 1 || ls[0].Attempts != i || !strings.Contains(ls[0].LastErr, "Forbidden") {
			t.Fatalf("attempt %d: %+v", i, ls)
		}
	}
	did = sweepResidue(context.Background(), dir, free, fail, func(time.Duration) {})
	if readLeases(leasePath(dir, b.Lane)) != nil || len(did) != 1 || !strings.Contains(did[0], "given up") {
		t.Fatalf("not given up: %v", did)
	}
}
