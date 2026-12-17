package axisrules

import (
	"reflect"
	"testing"
)

// A fix of the network place (the revert action_policy.revert_network_fields allows) borrows the network_issue default.
func TestVerifyCategoriesNetwork(t *testing.T) {
	for _, c := range []struct {
		cat, where string
		want       []string
	}{
		{"config_regression", "network", []string{"config_regression", "bad_deployment", "network_issue"}},
		{"network_issue", "network", []string{"network_issue"}},
		{"unknown", "network", []string{"unknown", "network_issue"}},
		{"network_issue", "startup_config", []string{"network_issue", "crash_loop_bad_config"}},
	} {
		if got := VerifyCategories(c.cat, c.where); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s/%s: %v, want %v", c.cat, c.where, got, c.want)
		}
	}
}
