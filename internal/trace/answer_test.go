package trace

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/port"
)

// atSource: a configured source that answers with 7 and keeps what it was asked.
type atSource struct{ got []port.Query }

func (s *atSource) Name() string { return "prometheus" }
func (s *atSource) Query(_ context.Context, q port.Query) (port.Result, error) {
	s.got = append(s.got, q)
	v := 7.0
	return port.Result{Value: &v}, nil
}

func TestPlayerAnswersUnrecorded(t *testing.T) {
	at := time.Date(2026, 12, 15, 16, 22, 19, 0, time.UTC)
	v := 1.0
	a := Attempt{Events: []Event{{Kind: KindQuery, Query: &Query{Source: "prometheus", Expr: "up", At: at, Value: &v}}}}
	pin := time.Date(2026, 12, 15, 16, 25, 0, 0, time.UTC)
	live := &atSource{}

	// off: an unrecorded query fails and is a miss; the configured source is never asked
	p := NewPlayer(a)
	src := p.Source("prometheus", live)
	if _, err := src.Query(context.Background(), port.Query{Expr: "rate(x[5m])", At: at}); !errors.Is(err, ErrNotRecorded) {
		t.Fatalf("off: err %v", err)
	}
	if len(live.got) != 0 || len(p.Misses()) != 1 || p.Unrecorded()["prometheus"] != 1 || len(p.Answered()) != 0 {
		t.Fatalf("off: asked %d misses %v unrecorded %v answered %v", len(live.got), p.Misses(), p.Unrecorded(), p.Answered())
	}

	// on: the recorded query still comes from the trace; the unrecorded ones go to the configured source, a query
	// without a time is asked at pin
	p = NewPlayer(a)
	p.AnswerUnrecorded([]string{"prometheus", " "}, pin)
	src = p.Source("prometheus", live)
	if r, err := src.Query(context.Background(), port.Query{Expr: "up", At: at}); err != nil || *r.Value != 1 {
		t.Fatalf("recorded: %v %v", r, err)
	}
	if r, err := src.Query(context.Background(), port.Query{Expr: "rate(x[5m])", At: at}); err != nil || *r.Value != 7 {
		t.Fatalf("answered: %v %v", r, err)
	}
	if _, err := src.Query(context.Background(), port.Query{Expr: "vector(1)"}); err != nil {
		t.Fatal(err)
	}
	if len(live.got) != 2 || !live.got[0].At.Equal(at) || !live.got[1].At.Equal(pin) {
		t.Fatalf("asked %+v", live.got)
	}
	// a query naming another source than the one it was given to is not answered by this one
	if _, err := src.Query(context.Background(), port.Query{Source: "logs", Expr: "logs:ns/web:grep:x"}); !errors.Is(err, ErrNotRecorded) {
		t.Fatalf("other source: err %v", err)
	}
	if len(p.Misses()) != 1 || p.Unrecorded()["prometheus"] != 2 || p.Unrecorded()["logs"] != 1 || p.Answered()["prometheus"] != 2 {
		t.Fatalf("on: misses %v unrecorded %v answered %v", p.Misses(), p.Unrecorded(), p.Answered())
	}
}
