package discriminate

import (
	"bytes"
	"os"
	"testing"
)

// Whatever reads the checklist by its path and whatever uses the embedded copy get the same bytes.
func TestLookalikeEmbeddedIsTheFile(t *testing.T) {
	b, err := os.ReadFile(LookalikeName)
	if err != nil {
		t.Fatal(err)
	}
	if len(Lookalike) == 0 || !bytes.Equal(b, Lookalike) {
		t.Fatal("embedded checklist differs from eval/discriminate/k8s-lookalike.yaml")
	}
}
