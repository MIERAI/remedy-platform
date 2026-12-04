package gitops

import "testing"

// max(10x, floor): a starved 5m CPU limit can go to 90m (the 10x rule alone allowed 50m); large steps stay refused.
func TestGrowthBound(t *testing.T) {
	mi := int64(1 << 20)
	for _, c := range []struct {
		key       string
		cur, next int64
		ok        bool
	}{
		{"limits.cpu", 5, 90, true},
		{"limits.cpu", 5, 100, true},
		{"limits.cpu", 5, 101, false},
		{"limits.cpu", 500, 5000, true},
		{"limits.cpu", 500, 5001, false},
		{"limits.memory", 4 * mi, 128 * mi, true},
		{"limits.memory", 4 * mi, 129 * mi, false},
		{"limits.memory", 96 * mi, 1024 * mi, false},
		{"limits.ephemeral-storage", 50 * mi, 1024 * mi, true},
		{"limits.ephemeral-storage", 1024 * mi, 11 * 1024 * mi, false},
		{"requests.cpu", 0, 64000, true}, // no current value: only the absolute bounds apply
	} {
		if got := growthOK(c.key, c.cur, c.next); got != c.ok {
			t.Errorf("%s %d → %d: %v", c.key, c.cur, c.next, got)
		}
	}
	if _, _, err := quantity("limits.ephemeral-storage", "2Ti"); err == nil {
		t.Error("2Ti ephemeral-storage accepted")
	}
	if q, n, err := quantity("requests.ephemeral-storage", "2Gi"); err != nil || q != "2Gi" || n != 2<<30 {
		t.Errorf("%s %d %v", q, n, err)
	}
}
