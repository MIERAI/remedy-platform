package server

import (
	"strings"
	"testing"
)

// Role-parity reads (broad kube, free SQL, raw) are for a synthetic data class only.
func TestParityReadsNeedSyntheticData(t *testing.T) {
	for _, tc := range []struct{ body, err string }{
		{"kube_objects: {kubeconfig: /k, broad: true}\n", "need data_class: synthetic"},
		{"kube_objects: {kubeconfig: /k, raw: true}\n", "need data_class: synthetic"},
		{"db_observe: {command: [psql], free_sql: true}\n", "need data_class: synthetic"},
		{"db_observe: {command: [psql], raw: true}\n", "need data_class: synthetic"},
		{"data_class: personal\ndb_observe: {command: [psql], free_sql: true}\n", "need data_class: synthetic"},
		{"data_class: production\nkube_objects: {kubeconfig: /k, broad: true}\n", "need data_class: synthetic"},
		{"data_class: synthetic\nkube_objects: {kubeconfig: /k, broad: true, raw: true}\ndb_observe: {command: [psql], free_sql: true, raw: true}\n", ""},
		{"kube_objects: {kubeconfig: /k}\ndb_observe: {command: [psql]}\n", ""}, // the fixed defaults need nothing
	} {
		_, err := loadYAML(t, labBase+tc.body)
		switch {
		case tc.err == "" && err != nil:
			t.Errorf("%q: unexpected error %v", tc.body, err)
		case tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)):
			t.Errorf("%q: want error %q, got %v", tc.body, tc.err, err)
		}
	}
}
