package kubestate

import (
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

const envLiveJSON = `{"items":[
 {"kind":"Deployment","metadata":{"name":"worker","managedFields":[{"time":"2026-12-09T09:50:00Z"}]},
  "spec":{"replicas":1,"selector":{"matchLabels":{"app":"worker"}},"template":{"metadata":{"labels":{"app":"worker"}},"spec":{"containers":[
   {"name":"worker","image":"shop/worker:1","env":[
     {"name":"WORK_TIME","value":"45s"},
     {"name":"BATCH","value":"10"},
     {"name":"DATABASE_URL","value":"postgres://u:secret2@db/x"},
     {"name":"FROM_SECRET","valueFrom":{"secretKeyRef":{"name":"s","key":"k"}}}]}]}}}},
 {"kind":"Deployment","metadata":{"name":"old","managedFields":[{"time":"2026-12-01T00:00:00Z"}]},
  "spec":{"replicas":1,"selector":{"matchLabels":{"app":"old"}},"template":{"metadata":{"labels":{"app":"old"}},"spec":{"containers":[
   {"name":"old","image":"o:1","env":[{"name":"POOL","value":"5"}]}]}}}}
]}`

const envDesiredYAML = `
- {apiVersion: apps/v1, kind: Deployment, metadata: {name: worker}, spec: {replicas: 1, template: {spec: {containers: [
    {name: worker, image: "shop/worker:1", env: [
      {name: WORK_TIME, value: "1s"},
      {name: BATCH, value: "10"},
      {name: DATABASE_URL, value: "postgres://u:secret1@db/x"},
      {name: FROM_SECRET, valueFrom: {secretKeyRef: {name: s, key: k}}},
      {name: GONE_LIVE, value: "true"}]}]}}}}
- {apiVersion: apps/v1, kind: Deployment, metadata: {name: old}, spec: {replicas: 1, template: {spec: {containers: [
    {name: old, image: "o:1", env: [{name: POOL, value: "50"}]}]}}}}
`

func TestEnvChanges(t *testing.T) {
	snap, err := Parse([]byte(envLiveJSON), nil)
	if err != nil {
		t.Fatal(err)
	}
	var desired []map[string]any
	if err := yaml.Unmarshal([]byte(envDesiredYAML), &desired); err != nil {
		t.Fatal(err)
	}
	since := time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC)
	got := snap.EnvChanges(desired, since)
	byVar := map[string]EnvChange{}
	for _, e := range got {
		byVar[e.Var] = e
	}
	if len(got) != 4 {
		t.Fatalf("%d changes, want 4 (WORK_TIME, DATABASE_URL, GONE_LIVE, POOL): %+v", len(got), got)
	}
	if e := byVar["WORK_TIME"]; !e.Shown || e.Live != "45s" || e.Desired != "1s" || !e.Recent {
		t.Errorf("WORK_TIME: %+v", e)
	}
	if e := byVar["DATABASE_URL"]; e.Shown || strings.Contains(e.Line(), "secret") {
		t.Errorf("a non-harmless value must not be shown: %q", e.Line())
	}
	if e := byVar["GONE_LIVE"]; !e.Unset {
		t.Errorf("GONE_LIVE: %+v", e)
	}
	if e := byVar["POOL"]; e.Recent {
		t.Errorf("POOL changed on an old object: not recent: %+v", e)
	}
	if _, ok := byVar["BATCH"]; ok {
		t.Error("an equal value is no change")
	}
	if _, ok := byVar["FROM_SECRET"]; ok {
		t.Error("valueFrom is not compared")
	}

	// evidence only: the drift check and its label do not count env changes, so no resync follows
	f := Facts{Namespace: "shop", DriftChecked: true, Drift: snap.Drift(desired, since), EnvChanges: got}
	if len(f.RecentDrift()) != 0 {
		t.Fatalf("env changes became drift: %+v", f.RecentDrift())
	}
	l := f.Labels()
	if l[LabelDrift] != "0" || l[LabelEnvChanged] != "3" {
		t.Errorf("labels drift=%q env_changed=%q, want 0 and 3", l[LabelDrift], l[LabelEnvChanged])
	}
	txt := f.Text()
	if !strings.Contains(txt, "Env changed live: Deployment worker container worker env WORK_TIME = 45s live (repository: 1s)") {
		t.Errorf("text lacks the WORK_TIME line:\n%s", txt)
	}
	if strings.Contains(txt, "secret1") || strings.Contains(txt, "secret2") {
		t.Error("a secret leaked into the text")
	}
	if strings.Contains(txt, "env POOL") {
		t.Error("an old change is not listed")
	}
	if !f.Notable() {
		t.Error("a recent env change is notable")
	}
	if !strings.Contains(txt, "was set outside gitops (kubectl set env / edit)") {
		t.Error("the reading hint goes with env changes")
	}

	// no env change: the context is exactly what it was before env changes existed (no label, no hint): the hint in
	// every incident's context changed what the model read in unrelated scenarios (2026-12-09 regression)
	f0 := Facts{Namespace: "shop", DriftChecked: true, Drift: snap.Drift(desired, since), Strays: []StrayFinding{{Kind: "Deployment", Name: "x", Recent: true}}}
	if _, ok := f0.Labels()[LabelEnvChanged]; ok {
		t.Errorf("env label without env changes: %v", f0.Labels())
	}
	if t0 := f0.Text(); strings.Contains(t0, "Env changed live") || strings.Contains(t0, "kubectl set env") {
		t.Errorf("env text without env changes:\n%s", t0)
	}
}
