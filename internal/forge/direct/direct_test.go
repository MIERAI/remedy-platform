package direct

import (
	"context"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/port"
)

type inner struct{ port.Forge }

func (inner) Get(context.Context, string, string) (port.PR, error) {
	return port.PR{State: "open"}, nil
}

func TestAppliedRoundTrip(t *testing.T) {
	at := time.Date(2026, 12, 17, 10, 0, 5, 0, time.UTC)
	pr := Applied(Repo("shop"), "remedy/x", at)
	f := Forge{Inner: inner{}}
	got, err := f.Get(context.Background(), pr.Repo, pr.ID)
	if err != nil || got.State != "merged" || !got.MergedAt.Equal(at) || got.Branch != "remedy/x" {
		t.Fatalf("%+v %v", got, err)
	}
	if p, _ := f.FindByBranch(context.Background(), pr.Repo, "remedy/x"); p != nil {
		t.Errorf("a direct change is never open")
	}
	if _, err := f.Checkout(context.Background(), pr.Repo); err == nil {
		t.Errorf("checkout of a pseudo repository")
	}
	if g, _ := f.Get(context.Background(), "/repo", "1"); g.State != "open" {
		t.Errorf("real repositories go to the inner forge")
	}
	if _, err := f.Get(context.Background(), Repo("shop"), "nonsense"); err == nil {
		t.Errorf("bad id accepted")
	}
}
