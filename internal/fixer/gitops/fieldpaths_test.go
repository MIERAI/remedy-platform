package gitops

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func obj(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := yaml.Unmarshal([]byte(s), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

const wl = `
kind: Deployment
metadata: {name: worker, labels: {app: worker}}
spec:
  replicas: 1
  template:
    metadata: {labels: {app: worker}}
    spec:
      containers:
        - name: worker
          image: r/worker:1
          env:
            - {name: WORK_TIME, value: 100ms}
            - {name: TX_TIMEOUT, value: 1s}
          resources: {limits: {cpu: 200m}}
      volumes:
        - {name: cfg, configMap: {name: c}}
`

func TestFieldPaths(t *testing.T) {
	base := obj(t, wl)
	cases := []struct{ name, edit, want string }{
		{"same", "", ""},
		{"replicas", "replicas: 1|replicas: 3", "replicas"},
		{"image", "r/worker:1|r/worker:2", "containers[worker].image"},
		{"env value", "value: 100ms|value: 45s", "containers[worker].env[WORK_TIME]"},
		{"env added", "          resources|            - {name: NEW, value: x}\n          resources", "containers[worker].env[NEW]"},
		{"cpu", "cpu: 200m|cpu: 3m", "containers[worker].resources.limits.cpu"},
		{"volume entry", "name: c}|name: other}", "volumes[cfg]"},
		{"pod label", "labels: {app: worker}}\n    spec|labels: {app: w2}}\n    spec", "template.metadata.labels.app"},
		{"affinity added", "      volumes:|      affinity: {podAffinity: {}}\n      volumes:", "affinity"},
	}
	for _, c := range cases {
		text := wl
		if c.edit != "" {
			from, to, _ := strings.Cut(c.edit, "|")
			if !strings.Contains(text, from) {
				t.Fatalf("%s: %q not in text", c.name, from)
			}
			text = strings.Replace(text, from, to, 1)
		}
		got := strings.Join(FieldPaths(base, obj(t, text)), ",")
		if got != c.want {
			t.Errorf("%s: got %q want %q", c.name, got, c.want)
		}
	}
	// never a value in a path; a missing side lists the object
	if got := FieldPaths(nil, base); len(got) == 0 {
		t.Error("nil before shows nothing")
	}
}
