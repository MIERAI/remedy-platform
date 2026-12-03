package casesrc

import (
	"context"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
)

func f(v float64) *float64 { return &v }

func TestQuery(t *testing.T) {
	c := &contract.Case{ID: "c1", Recorded: map[string]contract.Recorded{
		"top3":      {Source: "prometheus", Query: "q_top3", Value: f(0.9)},
		"noquery":   {Value: f(1)},
		"q_by_text": {Source: "loki", Text: "connection refused"},
		"other":     {Source: "prometheus", Query: "q_other", Value: f(2)},
	}}
	s := New(c)
	ctx := context.Background()
	for _, tc := range []struct {
		q       port.Query
		want    float64
		text    string
		wantErr string
	}{
		{q: port.Query{Source: "prometheus", Name: "top3", Expr: "q_top3"}, want: 0.9},
		{q: port.Query{Source: "prometheus", Name: "noquery", Expr: "anything"}, want: 1},
		{q: port.Query{Source: "loki", Expr: "q_by_text"}, text: "connection refused"},
		{q: port.Query{Source: "prometheus", Expr: "q_other"}, want: 2},
		{q: port.Query{Source: "prometheus", Name: "x", Expr: "q_other"}, want: 2},
		{q: port.Query{Source: "prometheus", Name: "top3", Expr: "q_top3_changed"}, wantErr: "differs"},
		{q: port.Query{Source: "loki", Name: "top3", Expr: "q_top3"}, wantErr: "differs"},
		{q: port.Query{Source: "prometheus", Expr: "unknown"}, wantErr: "no recorded result"},
	} {
		r, err := s.Query(ctx, tc.q)
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("%+v: want error %q, got %v", tc.q, tc.wantErr, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%+v: %v", tc.q, err)
			continue
		}
		if tc.text != "" {
			if r.Text != tc.text || r.Value != nil {
				t.Errorf("%+v: got %+v", tc.q, r)
			}
			continue
		}
		if r.Value == nil || *r.Value != tc.want {
			t.Errorf("%+v: got %+v", tc.q, r)
		}
	}
	if src, ok := NewSources(c).Get("anything"); !ok || src.Name() != Name {
		t.Fatal("Sources must serve any name")
	}
}
