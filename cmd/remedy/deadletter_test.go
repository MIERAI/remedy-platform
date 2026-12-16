package main

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/admission"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/deadletter"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/store"
)

func TestDeadLetterList(t *testing.T) {
	ctx := context.Background()
	db := filepath.Join(t.TempDir(), "remedy.db")
	st, err := store.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	p := &deadletter.Policy{MaxFailures: 1}
	in := port.Incident{ID: "inc-1", State: admission.StateDiagnosing, CreatedAt: at,
		Symptom: contract.Symptom{Fingerprint: "f", Labels: map[string]string{"alertname": "KubeJobFailuresRepeated"}}}
	w, _, _ := p.Failed(in, errors.New("model: 502"), at)
	w.State = admission.StateReportOnly
	other := port.Incident{ID: "inc-2", State: admission.StateResolved, CreatedAt: at, Symptom: contract.Symptom{Fingerprint: "g"}}
	for _, i := range []port.Incident{*w, other} {
		if err := st.PutIncident(ctx, i); err != nil {
			t.Fatal(err)
		}
	}
	st.Close()
	var out strings.Builder
	if err := runDeadLetter(ctx, &out, []string{"list", "-db", db}); err != nil {
		t.Fatal(err)
	}
	if s := out.String(); !strings.Contains(s, "inc-1") || strings.Contains(s, "inc-2") || !strings.Contains(s, "diagnose:error") ||
		!strings.Contains(s, "model: 502") || !strings.Contains(s, "KubeJobFailuresRepeated") {
		t.Errorf("list:\n%s", s)
	}
	if err := runDeadLetter(ctx, &out, []string{"retry"}); err == nil {
		t.Error("unknown subcommand accepted")
	}
	out.Reset()
	if err := writeDeadLetters(&out, nil); err != nil || !strings.Contains(out.String(), "没有") {
		t.Errorf("empty: %q", out.String())
	}
}
