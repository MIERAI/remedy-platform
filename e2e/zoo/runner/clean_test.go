package main

import (
	"strings"
	"testing"
	"time"
)

func TestLeftover(t *testing.T) {
	decl, err := parseDeclared(`apiVersion: apps/v1
kind: Deployment
metadata: {name: web, namespace: storefront-zoo}
---
apiVersion: batch/v1
kind: CronJob
metadata: {name: report}
---
apiVersion: autoscaling/v2
kind: HorizontalPodAutoscaler
metadata: {name: web}
`)
	if err != nil {
		t.Fatal(err)
	}
	sweep := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	obj := func(apiVersion, kind, name string, created time.Time, owner string) kobj {
		o := kobj{APIVersion: apiVersion, Kind: kind}
		o.Metadata.Name, o.Metadata.CreationTime = name, created
		if owner != "" {
			o.Metadata.OwnerReferences = append(o.Metadata.OwnerReferences, struct {
				Kind string `json:"kind"`
			}{owner})
		}
		return o
	}
	before, after := sweep.Add(-time.Minute), sweep.Add(time.Minute)
	for _, c := range []struct {
		o    kobj
		want string
	}{
		{obj("apps/v1", "Deployment", "web", before, ""), ""},
		{obj("autoscaling/v1", "HorizontalPodAutoscaler", "web", before, ""), ""}, // another version, same object
		{obj("batch/v1", "CronJob", "report", before, ""), ""},
		{obj("batch/v1", "Job", "report-1", after, "CronJob"), ""},                       // the declared CronJob's, after the reset
		{obj("batch/v1", "Job", "report-0", before, "CronJob"), "made before the reset"}, // its old template
		{obj("batch/v1", "Job", "export", after, ""), "not in the gitops repo"},          // a scenario's Job
		{obj("batch/v1", "CronJob", "nightly", before, ""), "not in the gitops repo"},    // a scenario's CronJob
		{obj("chaos-mesh.org/v1alpha1", "Schedule", "oom", before, ""), "not in the gitops repo"},
		{obj("v1", "Pod", "debug", before, ""), "not in the gitops repo"}, // bare pod
		{obj("v1", "Pod", "web-abc", before, "ReplicaSet"), ""},           // owned
		{obj("v1", "ServiceAccount", "default", before, ""), ""},
		{obj("v1", "ConfigMap", "kube-root-ca.crt", before, ""), ""},
		{obj("v1", "ConfigMap", "report-flags", before, ""), "not in the gitops repo"},
	} {
		if got := leftover(c.o, decl, sweep); got != c.want {
			t.Errorf("%s: %q, want %q", c.o.ref(), got, c.want)
		}
	}
}

func TestFpDiff(t *testing.T) {
	d := fpDiff("a\nb\n", "a\nc\n")
	if !strings.Contains(d, "+c") || !strings.Contains(d, "-b") {
		t.Fatal(d)
	}
}
