package main

import "testing"

func TestNeedsPoke(t *testing.T) {
	for in, want := range map[string]bool{
		"not observed: no target of storefront-zoob scraped yet": true,
		"SLOMetricAbsent slo=web-probe (pending)":                true,
		"ErrorBudgetBurn slo=order-intake (firing)":              false,
	} {
		if got := needsPoke([]string{in}); got != want {
			t.Errorf("%q: %v", in, got)
		}
	}
	if needsPoke(nil) {
		t.Error("no alert: poked")
	}
}
