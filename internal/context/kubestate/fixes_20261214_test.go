package kubestate

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
)

var fxT0 = time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

func fxSnap(t *testing.T, items ...map[string]any) *Snapshot {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"items": items})
	s, err := Parse(b, nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func fxDeploy(name string, written time.Time) map[string]any {
	return map[string]any{"kind": "Deployment", "metadata": map[string]any{"name": name, "creationTimestamp": fxT0.Add(-48 * time.Hour),
		"managedFields": []any{map[string]any{"manager": "kubectl", "operation": "Update", "time": written}}},
		"spec": map[string]any{"replicas": 2, "template": map[string]any{"spec": map[string]any{"containers": []any{map[string]any{"name": name, "image": name + ":1"}}}}}}
}

func fxCron(name string, created time.Time, suspend bool, cmd ...string) map[string]any {
	return map[string]any{"kind": "CronJob", "metadata": map[string]any{"name": name, "creationTimestamp": created},
		"spec": map[string]any{"schedule": "* * * * *", "suspend": suspend, "jobTemplate": map[string]any{"spec": map[string]any{"template": map[string]any{
			"spec": map[string]any{"containers": []any{map[string]any{"name": "c", "image": "curl", "command": cmd}}}}}}}}
}

func TestNamesObject(t *testing.T) {
	for _, c := range []struct {
		text, kind, name string
		want             bool
	}{
		{"curl -X PATCH https://k/apis/apps/v1/namespaces/ns/deployments/api/scale", "Deployment", "api", true},
		{"kubectl scale deployment api --replicas=0", "Deployment", "api", true},
		{"kubectl scale deploy/api --replicas=0", "Deployment", "api", true},
		{"kubectl patch statefulset.apps/db -p x", "StatefulSet", "db", true},
		{"kubectl edit svc web", "Service", "web", true},
		{"kubectl scale deployment api-gateway --replicas=0", "Deployment", "api", false},
		{"curl http://api:8080/healthz", "Deployment", "api", false},
		{"kubectl scale deployment myapi", "Deployment", "api", false},
		{"kubectl scale deployment api", "StatefulSet", "api", false},
		{"kubectl get configmap/api", "Deployment", "api", false},
	} {
		if got := namesObject(c.text, c.kind, c.name); got != c.want {
			t.Errorf("%q %s/%s: %v", c.text, c.kind, c.name, got)
		}
	}
}

func TestStrayDrives(t *testing.T) {
	written := fxT0.Add(-3 * time.Minute)
	scaler := "TOKEN=$(cat /var/run/secrets/token); curl -X PATCH https://kubernetes/apis/apps/v1/namespaces/ns/deployments/api/scale"
	s := fxSnap(t,
		fxDeploy("api", written),
		fxCron("scaler", fxT0.Add(-6*time.Minute), false, "sh", "-c", scaler),
		fxCron("late", fxT0.Add(-1*time.Minute), false, "sh", "-c", scaler),     // made after the drift was written
		fxCron("paused", fxT0.Add(-6*time.Minute), true, "sh", "-c", scaler),    // suspended: runs nothing
		fxCron("caller", fxT0.Add(-6*time.Minute), false, "curl", "http://api"), // calls the service, names no object
	)
	drift := []DriftFinding{{Kind: "Deployment", Name: "api", Diffs: []string{"replicas 0 (desired 2)"}, ChangedAt: written, Recent: true}}
	strays := []StrayFinding{
		{Kind: "CronJob", Name: "scaler", CreatedAt: fxT0.Add(-6 * time.Minute)},
		{Kind: "CronJob", Name: "late", CreatedAt: fxT0.Add(-1 * time.Minute)},
		{Kind: "CronJob", Name: "paused", CreatedAt: fxT0.Add(-6 * time.Minute)},
		{Kind: "CronJob", Name: "caller", CreatedAt: fxT0.Add(-6 * time.Minute)},
	}
	if got := s.StrayDrives(strays, drift); !reflect.DeepEqual(got, []string{"CronJob/scaler>Deployment/api"}) {
		t.Fatalf("pairs: %v", got)
	}
	// an old drift (not recent) is not this fault's
	old := []DriftFinding{{Kind: "Deployment", Name: "api", ChangedAt: written}}
	if got := s.StrayDrives(strays, old); got != nil {
		t.Fatalf("old drift: %v", got)
	}
	// the pairs are what decide reads
	l := map[string]string{LabelStrayDrives: strings.Join(s.StrayDrives(strays, drift), "+")}
	if got := axisrules.StrayDrives(l, "Deployment", "api"); !reflect.DeepEqual(got, []string{"CronJob/scaler"}) {
		t.Fatalf("decide reads %v", got)
	}
}

func TestDriftMemory(t *testing.T) {
	var m driftMemory
	startsAt := fxT0.Add(-2 * time.Minute)
	since, forget := startsAt.Add(-2*time.Hour), fxT0.Add(-4*time.Hour)
	drifted := []DriftFinding{{Kind: "Deployment", Name: "postgres", Diffs: []string{"container postgres image b (desired a)"}, ChangedAt: fxT0.Add(-3 * time.Minute), Recent: true}}
	// first look: the drift is there, nothing restored; it is remembered
	if got := m.restored("ns", fxSnap(t, fxDeploy("postgres", fxT0.Add(-3*time.Minute))), drifted, startsAt, since, fxT0, forget); got != nil {
		t.Fatalf("first: %v", got)
	}
	// a minute later the object was put back (written after the symptom started) and matches the repository
	now := fxT0.Add(time.Minute)
	if got := m.restored("ns", fxSnap(t, fxDeploy("postgres", fxT0.Add(30*time.Second))), nil, startsAt, since, now, forget); !reflect.DeepEqual(got, []string{"Deployment/postgres"}) {
		t.Fatalf("restored: %v", got)
	}
	if d, _ := m.diffsOf("ns", "Deployment/postgres"); !strings.Contains(d, "image b") {
		t.Fatalf("diffs: %q", d)
	}
	// negatives: another namespace; a symptom that started after the restoring write (an earlier fault, a reset);
	// the object still drifting
	if got := m.restored("other", fxSnap(t, fxDeploy("postgres", fxT0.Add(30*time.Second))), nil, startsAt, since, now, forget); got != nil {
		t.Fatalf("other namespace: %v", got)
	}
	if got := m.restored("ns", fxSnap(t, fxDeploy("postgres", fxT0.Add(30*time.Second))), nil, fxT0.Add(5*time.Minute), since, now, forget); got != nil {
		t.Fatalf("restored before the symptom: %v", got)
	}
	if got := m.restored("ns", fxSnap(t, fxDeploy("postgres", fxT0.Add(30*time.Second))), drifted, startsAt, since, now, forget); got != nil {
		t.Fatalf("still drifting: %v", got)
	}
}

// Both switches off: no label, no line (the provider's output is as before).
func TestFixesOffNothing(t *testing.T) {
	p := &Provider{}
	s := fxSnap(t, fxDeploy("api", fxT0), fxCron("scaler", fxT0.Add(-time.Hour), false, "kubectl scale deployment api --replicas=0"))
	f := Facts{DriftChecked: true, Drift: []DriftFinding{{Kind: "Deployment", Name: "api", ChangedAt: fxT0, Recent: true}},
		Strays: []StrayFinding{{Kind: "CronJob", Name: "scaler", CreatedAt: fxT0.Add(-time.Hour)}}}
	if l, lines := p.fixes20261214("ns", s, f, fxT0, fxT0); l != nil || lines != nil {
		t.Fatalf("off: %v %v", l, lines)
	}
	p.StrayOverDrift = true
	l, lines := p.fixes20261214("ns", s, f, fxT0, fxT0)
	if l[LabelStrayDrives] != "CronJob/scaler>Deployment/api" || len(lines) != 1 || !strings.Contains(lines[0], "Stray drives drift") {
		t.Fatalf("on: %v %v", l, lines)
	}
	if _, ok := l[LabelDriftRestored]; ok {
		t.Fatal("drift_memory off: no restored label")
	}
}

// decide reads the labels this package writes (the names are not imported there).
func TestFixesLabelNames(t *testing.T) {
	f := axisrules.FactsOf(map[string]string{LabelDriftRestored: "1"})
	if !f.DriftRestored {
		t.Fatalf("decide does not read %s", LabelDriftRestored)
	}
}
