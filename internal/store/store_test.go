package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
)

func f64(v float64) *float64 { return &v }

func open(t *testing.T) (*Store, *time.Time) {
	t.Helper()
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "remedy.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return now }
	return s, &now
}

func TestIncidents(t *testing.T) {
	ctx := context.Background()
	s, now := open(t)
	inc := port.Incident{ID: "inc-1", State: "open", Symptom: contract.Symptom{ID: "s1", Fingerprint: "fp-a", Kind: "latency-burn"}}
	if err := s.PutIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetIncident(ctx, "inc-1")
	if err != nil || got == nil || got.Symptom.Kind != "latency-burn" || got.CreatedAt.IsZero() {
		t.Fatalf("get = %+v, %v", got, err)
	}
	if none, err := s.GetIncident(ctx, "nope"); none != nil || err != nil {
		t.Fatalf("missing = %+v, %v", none, err)
	}
	if f, _ := s.FindOpenByFingerprint(ctx, "fp-a"); f == nil || f.ID != "inc-1" {
		t.Fatalf("find open = %+v", f)
	}
	*now = now.Add(time.Minute)
	got.State = "resolved"
	if err := s.PutIncident(ctx, *got); err != nil {
		t.Fatal(err)
	}
	if f, _ := s.FindOpenByFingerprint(ctx, "fp-a"); f != nil {
		t.Fatalf("resolved incident still open: %+v", f)
	}
	s.PutIncident(ctx, port.Incident{ID: "inc-2", State: "pr-open", Symptom: contract.Symptom{Fingerprint: "fp-b"}})
	s.PutIncident(ctx, port.Incident{ID: "inc-3", State: "verifying", Symptom: contract.Symptom{Fingerprint: "fp-c"}})
	l, err := s.ListByState(ctx, "pr-open", "verifying")
	if err != nil || len(l) != 2 {
		t.Fatalf("list = %+v, %v", l, err)
	}
	all, _ := s.ListByState(ctx)
	if len(all) != 3 {
		t.Fatalf("all = %d", len(all))
	}
}

func TestRejection(t *testing.T) {
	ctx := context.Background()
	s, now := open(t)
	if _, _, _, found, err := s.GetRejection(ctx, "p1"); found || err != nil {
		t.Fatalf("found=%v err=%v", found, err)
	}
	ev := []contract.Evidence{{Name: "top3_share", Value: f64(0.93), At: *now}}
	if err := s.PutRejection(ctx, "p1", "这里本来就这样", ev, *now); err != nil {
		t.Fatal(err)
	}
	reason, got, at, found, err := s.GetRejection(ctx, "p1")
	if err != nil || !found || reason != "这里本来就这样" || len(got) != 1 || *got[0].Value != 0.93 || !at.Equal(*now) {
		t.Fatalf("reason=%q ev=%+v at=%v found=%v err=%v", reason, got, at, found, err)
	}
}

func TestCountPRsSince(t *testing.T) {
	ctx := context.Background()
	s, now := open(t)
	start := *now
	put := func(id, pr string) {
		t.Helper()
		if err := s.PutIncident(ctx, port.Incident{ID: id, State: "pr-open", PR: &port.PR{ID: pr, Repo: "/r"},
			Proposal: &contract.Proposal{ID: "p-" + id}}); err != nil {
			t.Fatal(err)
		}
	}
	put("i1", "remedy/a")
	put("i1", "remedy/a") // same PR again: counted once
	*now = now.Add(500 * time.Millisecond)
	put("i2", "remedy/b")
	*now = now.Add(25 * time.Hour)
	put("i3", "remedy/c")
	n, err := s.CountPRsSince(ctx, "/r", start)
	if err != nil || n != 3 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	n, _ = s.CountPRsSince(ctx, "/r", now.Add(-24*time.Hour))
	if n != 1 {
		t.Fatalf("last 24h = %d", n)
	}
	n, _ = s.CountPRsSince(ctx, "/other", start)
	if n != 0 {
		t.Fatalf("other repo = %d", n)
	}
}

func TestReopenMigrates(t *testing.T) {
	ctx := context.Background()
	p := filepath.Join(t.TempDir(), "x.db")
	s, err := Open(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	s.PutIncident(ctx, port.Incident{ID: "a", State: "open"})
	s.Close()
	s, err = Open(ctx, p) // migrations are not re-applied
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if inc, _ := s.GetIncident(ctx, "a"); inc == nil {
		t.Fatal("data lost on reopen")
	}
	m, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	m.Close()
}
