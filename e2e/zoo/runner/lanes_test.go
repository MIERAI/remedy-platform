package main

import "testing"

func TestExclusiveLast(t *testing.T) {
	in := []*Scenario{{ID: "a"}, {ID: "x", Exclusive: true}, {ID: "b"}, {ID: "y", Exclusive: true}, {ID: "c"}}
	got := exclusiveLast(in)
	want := []string{"a", "b", "c", "x", "y"}
	if len(got) != len(want) {
		t.Fatalf("len %d, want %d", len(got), len(want))
	}
	for i, s := range got {
		if s.ID != want[i] {
			t.Errorf("got[%d] = %s, want %s", i, s.ID, want[i])
		}
	}
}
