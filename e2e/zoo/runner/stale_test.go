package main

import (
	"strings"
	"testing"
)

func TestStalePods(t *testing.T) {
	pods := `{"items":[
	 {"metadata":{"name":"web-1","ownerReferences":[{"kind":"ReplicaSet"}]},
	  "spec":{"containers":[{"env":[{"name":"DB","valueFrom":{"secretKeyRef":{"name":"postgres-app","key":"uri"}}}]}]},
	  "status":{"phase":"Running","startTime":"2026-12-02T19:25:00Z"}},
	 {"metadata":{"name":"web-2","ownerReferences":[{"kind":"ReplicaSet"}]},
	  "spec":{"containers":[{"env":[{"name":"DB","valueFrom":{"secretKeyRef":{"name":"postgres-app","key":"uri"}}}]}]},
	  "status":{"phase":"Running","startTime":"2026-12-02T19:45:00Z"}},
	 {"metadata":{"name":"api-1","ownerReferences":[{"kind":"ReplicaSet"}]},
	  "spec":{"containers":[{"envFrom":[{"configMapRef":{"name":"flags"}}]}]},
	  "status":{"phase":"Running","startTime":"2026-12-02T19:25:00Z"}},
	 {"metadata":{"name":"worker-1","ownerReferences":[{"kind":"ReplicaSet"}]},
	  "spec":{"containers":[{}],"volumes":[{"projected":{"sources":[{"secret":{"name":"postgres-app"}}]}}]},
	  "status":{"phase":"Running","startTime":"2026-12-02T19:00:00Z"}},
	 {"metadata":{"name":"report-1","ownerReferences":[{"kind":"Job"}]},
	  "spec":{"containers":[{"envFrom":[{"secretRef":{"name":"postgres-app"}}]}]},
	  "status":{"phase":"Running","startTime":"2026-12-02T19:00:00Z"}},
	 {"metadata":{"name":"pending-1"},"spec":{"containers":[{"envFrom":[{"secretRef":{"name":"postgres-app"}}]}]},"status":{"phase":"Pending"}}
	]}`
	secrets := `{"items":[{"metadata":{"name":"postgres-app","creationTimestamp":"2026-12-01T10:00:00Z",
	  "managedFields":[{"manager":"kubectl-client-side-apply","time":"2026-12-01T10:00:00Z"},{"manager":"kubectl-patch","time":"2026-12-02T19:24:00Z"},{"manager":"kubectl-client-side-apply","time":"2026-12-02T19:40:00Z"}]}}]}`
	cms := `{"items":[{"metadata":{"name":"flags","creationTimestamp":"2026-12-01T10:00:00Z"}}]}`
	got, err := stalePods([]byte(pods), []byte(secrets), []byte(cms))
	if err != nil {
		t.Fatal(err)
	}
	// web-1 started 19:25 with the patched secret, put back 19:40; worker-1 mounts it (projected); web-2 started after;
	// api-1's ConfigMap never changed; the Job's pod and the pending pod are left alone
	if len(got) != 2 || got["web-1"] == "" || got["worker-1"] == "" {
		t.Fatalf("got %v", got)
	}
	if !strings.Contains(got["web-1"], "secret/postgres-app changed 2026-12-02T19:40:00Z") {
		t.Fatalf("reason %q", got["web-1"])
	}
}
