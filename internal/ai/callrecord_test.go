package ai

import (
	"context"
	"sync"
	"testing"
)

// Concurrent diagnoses on one model: each context's record holds exactly its own calls; the model's log holds all.
func TestCallRecordPerContext(t *testing.T) {
	m, err := NewCommandModel(ModelConfig{ID: "m", Command: []string{"sh", "-c", "sleep 0.05; echo ok"}})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	const runs, calls = 4, 3
	got := make([]int, runs)
	var wg sync.WaitGroup
	for i := range runs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, rec := WithCallRecord(context.Background())
			for range calls {
				if _, err := m.Complete(ctx, "p"); err != nil {
					t.Error(err)
				}
			}
			got[i] = len(rec())
		}()
	}
	wg.Wait()
	for i, n := range got {
		if n != calls {
			t.Errorf("run %d recorded %d calls, want %d", i, n, calls)
		}
	}
	if m.NCalls() != runs*calls {
		t.Errorf("model log %d, want %d", m.NCalls(), runs*calls)
	}
	RecordCall(context.Background(), m.log[0]) // no record: nothing happens
}
