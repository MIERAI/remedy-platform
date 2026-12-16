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
	"sort"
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

// windowProm: a fake Prometheus over a timeline of firing alerts: instant ALERTS / ALERTS_FOR_STATE at the query time,
// max_over_time(ALERTS{…}[<n>ms]) over the window before it. Records every query.
type windowProm struct {
	on      map[string][2]time.Time // alertname → firing [from, to)
	queries []string
	fail    bool // the window query fails
}

func (p *windowProm) Vector(_ context.Context, expr string, at time.Time) ([]prometheus.Sample, error) {
	p.queries = append(p.queries, expr)
	from, to := at, at
	if strings.HasPrefix(expr, "max_over_time(") {
		if p.fail {
			return nil, fmt.Errorf("prometheus down")
		}
		var ms int64
		fmt.Sscanf(expr[strings.LastIndexByte(expr, '[')+1:], "%dms", &ms)
		from = at.Add(-time.Duration(ms) * time.Millisecond)
	}
	var out []prometheus.Sample
	for _, name := range sortedNames(p.on) {
		sp := p.on[name]
		inWindow := from.Before(to) && !sp[0].After(to) && sp[1].After(from)
		instant := !sp[0].After(at) && sp[1].After(at)
		if !inWindow && !instant {
			continue
		}
		l := map[string]string{"alertname": name, "namespace": "n", "pod": name + "-7c9d8f6b5d-x2k4p"}
		v := 1.0
		if strings.HasPrefix(expr, "ALERTS_FOR_STATE") {
			v = float64(sp[0].Unix())
		}
		out = append(out, prometheus.Sample{Labels: l, Value: v})
	}
	return out, nil
}

func sortedNames(m map[string][2]time.Time) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// dead_letter on: an alert that fired and cleared between two scans is counted (once), with one more query per scan;
// alerts a scan saw, alerts still firing, and alerts no rule maps are not. Off: the scanner's queries as before.
func TestUnseenBetweenScans(t *testing.T) {
	t0 := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	timeline := func() map[string][2]time.Time {
		return map[string][2]time.Time{
			"KubePodCrashLooping":  {at(12), at(18)}, // between the scans at 10 and 20: never seen
			"KubePodNotReady":      {at(5), at(15)},  // seen at 10, cleared before 20: seen
			"KubeContainerWaiting": {at(15), at(40)}, // still firing at 20: seen
			"AppQueueSlow":         {at(11), at(12)}, // between, but no rule maps it: not an incident anyway
		}
	}
	scans := []int{0, 10, 20, 30}
	for _, on := range []bool{false, true} {
		p := &windowProm{on: timeline()}
		var dl *DeadLetters
		if on {
			dl = &DeadLetters{}
		}
		a := &Alerts{Q: p, Mapper: dlMapper(t), DeadLetters: dl}
		perScan := make([]int, len(scans))
		for i, s := range scans {
			before := len(p.queries)
			if _, err := a.Scan(context.Background(), at(s)); err != nil {
				t.Fatal(err)
			}
			perScan[i] = len(p.queries) - before
		}
		windows := 0
		for _, q := range p.queries {
			if strings.HasPrefix(q, "max_over_time(") {
				windows++
				if q != `max_over_time(ALERTS{alertstate="firing"}[10000ms])` {
					t.Errorf("window query %q", q)
				}
			}
		}
		if !on {
			if windows != 0 || fmt.Sprint(perScan) != "[1 2 2 2]" {
				t.Fatalf("off: queries per scan %v, window queries %d; want [1 2 2 2] and none", perScan, windows)
			}
			continue
		}
		if windows != 3 || fmt.Sprint(perScan) != "[1 3 3 3]" { // the first scan has nothing to look back over
			t.Fatalf("on: queries per scan %v, window queries %d; want [1 3 3 3] and 3", perScan, windows)
		}
		if got := dl.RoundUnseen(); fmt.Sprint(got) != "[{KubePodCrashLooping 1}]" {
			t.Fatalf("unseen %v, want KubePodCrashLooping once", got)
		}
		var m strings.Builder
		_ = dl.WriteMetrics(&m)
		if !strings.Contains(m.String(), `remedy_intake_unseen_total{alertname="KubePodCrashLooping"} 1`) || strings.Contains(m.String(), `unseen_total{alertname="AppQueueSlow"}`) {
			t.Errorf("metrics:\n%s", m.String())
		}
	}
	// a failed window query only skips the count: the scan itself succeeds
	p := &windowProm{on: timeline(), fail: true}
	a := &Alerts{Q: p, Mapper: dlMapper(t), DeadLetters: &DeadLetters{}}
	for _, s := range scans {
		if _, err := a.Scan(context.Background(), at(s)); err != nil {
			t.Fatalf("scan with a failing window query: %v", err)
		}
	}
}
