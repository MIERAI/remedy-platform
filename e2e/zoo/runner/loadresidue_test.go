package main

import (
	"reflect"
	"testing"
)

func TestLoadExtras(t *testing.T) {
	out := "deployment.apps/blackbox-exporter\ndeployment.apps/users\ndeployment.apps/users-zoob\ndeployment.apps/users-zooc\ndeployment.apps/order-burst\ndeployment.apps/spike\n"
	if got, want := loadExtras(out), []string{"order-burst", "spike"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("extras %v, want %v", got, want)
	}
	if got := loadExtras("deployment.apps/users\ndeployment.apps/blackbox-exporter\n"); len(got) != 0 {
		t.Fatalf("the baseline is not residue: %v", got)
	}
	if got := loadExtras(""); len(got) != 0 {
		t.Fatalf("empty: %v", got)
	}
}
