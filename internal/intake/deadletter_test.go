package intake

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

func dlMapper(t *testing.T) *Mapper {
	t.Helper()
	m, err := NewMapper(MappingConfig{Presets: []string{"ignore-meta", "kube-prometheus"}})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func readLetters(t *testing.T, path string) []DeadLetter {
	t.Helper()
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []DeadLetter
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var l DeadLetter
		if err := json.Unmarshal(sc.Bytes(), &l); err != nil {
			t.Fatalf("dead-letter line %q: %v", sc.Text(), err)
		}
		out = append(out, l)
	}
	return out
}

// The excerpt never carries a secret value nor more than ExcerptMax bytes; a secret that crosses the cut is hidden too.
func TestExcerptRedactsAndCaps(t *testing.T) {
	tok := "ghp_" + strings.Repeat("a", 36)
	body := []byte(`{"version":"4","alerts":[{"labels":{"db_password":"hunter2-very-secret","x":"y"},` +
		`"annotations":{"runbook":"https://u:pw-in-url@example.invalid/r","auth":"Bearer ` + strings.Repeat("b", 30) + `"},` +
		`"tok":"` + tok + `"` + strings.Repeat(" ", 400) + `"api_key": "zzzz-cut-secret-zzzz` + strings.Repeat("z", 200) + "\nTAIL-MARKER")
	got := Excerpt(body)
	if len(got) > ExcerptMax {
		t.Fatalf("excerpt %d bytes, max %d", len(got), ExcerptMax)
	}
	for _, leak := range []string{"hunter2", "pw-in-url", strings.Repeat("b", 30), tok, "cut-secret", "TAIL-MARKER"} {
		if strings.Contains(got, leak) {
			t.Errorf("excerpt leaks %q: %s", leak, got)
		}
	}
	if !strings.Contains(got, `"db_password":"REDACTED"`) {
		t.Errorf("the JSON secret member is not visibly hidden: %s", got)
	}
	if e := Excerpt([]byte("héllo\xffworld")); e != "héllo?world" {
		t.Errorf("invalid UTF-8: %q", e)
	}
	long := strings.Repeat("é", ExcerptMax) // 2 bytes each: the cut must not split a rune
	if e := Excerpt([]byte(long)); len(e) > ExcerptMax || !strings.HasPrefix(long, e) || len(e) < ExcerptMax-1 {
		t.Errorf("cut at a rune boundary: %d bytes", len(e))
	}
}

// An unparseable push: 400 as before, and one dead letter (metadata + redacted excerpt, never the body); off: no file.
func TestWebhookUnparseableToDeadLetter(t *testing.T) {
	body := `{"version":"4","alerts":[{"labels":{"password":"s3cr3t"}` + strings.Repeat("x", 2000) + "END-OF-BODY"
	for _, on := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "dl.jsonl")
		w := &Webhook{Mapper: dlMapper(t)}
		if on {
			w.DeadLetters = &DeadLetters{File: path, Now: func() time.Time { return time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC) }}
		}
		rec := httptest.NewRecorder()
		w.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/alertmanager", strings.NewReader(body)))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("on=%v: status %d, want 400 (unchanged)", on, rec.Code)
		}
		ls := readLetters(t, path)
		if !on {
			if ls != nil {
				t.Fatalf("off: a dead-letter file was written")
			}
			continue
		}
		if len(ls) != 1 {
			t.Fatalf("dead letters %+v, want 1", ls)
		}
		l := ls[0]
		if l.Reason != ReasonUnparseable || l.Length != len(body) || len(l.SHA256) != 16 || l.Error == "" || !l.At.Equal(time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)) {
			t.Errorf("dead letter %+v", l)
		}
		raw, _ := os.ReadFile(path)
		if bytes.Contains(raw, []byte("s3cr3t")) || bytes.Contains(raw, []byte("END-OF-BODY")) || len(l.Excerpt) > ExcerptMax {
			t.Errorf("the file holds a secret or the whole body: %s", raw)
		}
		if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("file mode %v %v, want 0600", fi.Mode().Perm(), err)
		}
		var m strings.Builder
		_ = w.DeadLetters.WriteMetrics(&m)
		if !strings.Contains(m.String(), `remedy_intake_dead_letters_total{reason="unparseable"} 1`) {
			t.Errorf("metrics:\n%s", m.String())
		}
	}
}

// Unmapped alerts: counted once per occurrence (the scanner sees a firing alert every scan, Alertmanager re-sends
// it), by alert name; alerts an ignore rule drops are not counted; mapped ones are not either.
func TestUnmappedCountedOncePerOccurrence(t *testing.T) {
	dl := &DeadLetters{}
	w := &Webhook{Mapper: dlMapper(t), DeadLetters: dl, Sink: func(context.Context, []contract.Symptom) error { return nil }}
	start := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	a := func(name, q string, st time.Time) AlertmanagerAlert {
		return AlertmanagerAlert{Status: "firing", Labels: map[string]string{"alertname": name, "queue": q}, StartsAt: st}
	}
	p := AlertmanagerPayload{Version: "4", Alerts: []AlertmanagerAlert{
		a("AppQueueSlow", "q1", start), a("AppQueueSlow", "q2", start), a("Watchdog", "", start),
		{Status: "firing", Labels: map[string]string{"alertname": "KubePodCrashLooping", "namespace": "n", "pod": "p"}, StartsAt: start},
		{Status: "resolved", Labels: map[string]string{"alertname": "Other"}, StartsAt: start, EndsAt: start.Add(time.Minute)},
	}}
	for range 3 { // re-sent
		w.Symptoms(p)
	}
	w.Symptoms(AlertmanagerPayload{Alerts: []AlertmanagerAlert{a("AppQueueSlow", "q1", start.Add(time.Hour))}}) // a new occurrence
	q := scannerProm{samples: []prometheus.Sample{{Labels: map[string]string{"__name__": "ALERTS", "alertstate": "firing", "alertname": "DiskSlow", "disk": "d"}, Value: 1}},
		forState: []prometheus.Sample{{Labels: map[string]string{"__name__": "ALERTS_FOR_STATE", "alertname": "DiskSlow", "disk": "d"}, Value: float64(start.Unix())}}}
	sc := &Alerts{Q: q, Mapper: dlMapper(t), DeadLetters: dl}
	for range 4 {
		if _, err := sc.Scan(context.Background(), start.Add(5*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	top := dl.Round()
	want := []NameCount{{"AppQueueSlow", 3}, {"DiskSlow", 1}}
	if fmt.Sprint(top) != fmt.Sprint(want) {
		t.Fatalf("round %v, want %v", top, want)
	}
	if again := dl.Round(); len(again) != 0 {
		t.Fatalf("round not reset: %v", again)
	}
	var m strings.Builder
	_ = dl.WriteMetrics(&m)
	for _, line := range []string{`remedy_intake_unmapped_total{alertname="AppQueueSlow"} 3`, `remedy_intake_unmapped_total{alertname="DiskSlow"} 1`} {
		if !strings.Contains(m.String(), line) {
			t.Errorf("metrics lack %s:\n%s", line, m.String())
		}
	}
	if strings.Contains(m.String(), "Watchdog") || strings.Contains(m.String(), "KubePod") || strings.Contains(m.String(), "Other") {
		t.Errorf("ignored / mapped / resolved alerts counted:\n%s", m.String())
	}
}

type scannerProm struct{ samples, forState []prometheus.Sample }

func (p scannerProm) Vector(_ context.Context, expr string, _ time.Time) ([]prometheus.Sample, error) {
	if strings.HasPrefix(expr, "ALERTS_FOR_STATE") {
		return p.forState, nil
	}
	return p.samples, nil
}

// The round lists at most 10 names, most frequent first; the metric's alertname values are bounded.
func TestUnmappedRoundTopAndBound(t *testing.T) {
	dl := &DeadLetters{}
	at := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	for i := range maxNames + 50 {
		for j := range i%3 + 1 {
			dl.Unmapped("alertmanager", map[string]string{"alertname": fmt.Sprintf("A%03d", i), "j": fmt.Sprint(j)}, at)
		}
	}
	top := dl.Round()
	if len(top) != 10 || top[0].Name != otherName || top[1].Count != 3 || top[1].Name != "A002" {
		t.Fatalf("round %v", top)
	}
	var m strings.Builder
	_ = dl.WriteMetrics(&m)
	if n := strings.Count(m.String(), "remedy_intake_unmapped_total{"); n != maxNames+1 {
		t.Fatalf("%d alertname series, want %d (bounded + _other)", n, maxNames+1)
	}
	var nilDL *DeadLetters // off: every method is a no-op
	nilDL.Unmapped("x", nil, at)
	nilDL.Dropped(ReasonUnparseable, []byte("x"), nil)
	if nilDL.Round() != nil || nilDL.WriteMetrics(&m) != nil {
		t.Fatal("nil DeadLetters is not a no-op")
	}
}
