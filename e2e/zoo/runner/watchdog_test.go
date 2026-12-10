package main

import "testing"

func TestPressure(t *testing.T) {
	ok := `{"items":[{"metadata":{"name":"n"},"status":{"conditions":[{"type":"MemoryPressure","status":"False"},{"type":"Ready","status":"True"}]}}]}`
	bad := `{"items":[{"metadata":{"name":"n"},"status":{"conditions":[{"type":"DiskPressure","status":"True"},{"type":"Ready","status":"True"}]}}]}`
	if got := pressure([]byte(ok)); got != "" {
		t.Errorf("ok: %q", got)
	}
	if got := pressure([]byte(bad)); got != "n DiskPressure" {
		t.Errorf("bad: %q", got)
	}
}
