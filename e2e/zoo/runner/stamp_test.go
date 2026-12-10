package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

func baseStamp(now time.Time) *cleanStamp {
	return &cleanStamp{Version: stampVersion, Cluster: "k3d-z", NS: "storefront-zoo", At: now.Add(-10 * time.Minute),
		Swept: now.Add(-11 * time.Minute), Baseline: "abc", Pods: []string{"api-1/u1", "web-1/u2"}}
}

func TestStampVerdict(t *testing.T) {
	now := time.Date(2026, 12, 11, 3, 0, 0, 0, time.UTC)
	pods := []string{"web-1/u2", "api-1/u1"} // order must not matter
	age := 2 * time.Hour
	cases := []struct {
		name   string
		mut    func(*cleanStamp)
		pods   []string
		base   string
		cl, ns string
		want   string // substring of the reason; "" = usable
	}{
		{"usable", func(*cleanStamp) {}, pods, "abc", "k3d-z", "storefront-zoo", ""},
		{"no stamp", nil, pods, "abc", "k3d-z", "storefront-zoo", "no stamp"},
		{"version", func(s *cleanStamp) { s.Version = 9 }, pods, "abc", "k3d-z", "storefront-zoo", "version"},
		{"cluster", func(s *cleanStamp) {}, pods, "abc", "k3d-other", "storefront-zoo", "another cluster"},
		{"namespace", func(s *cleanStamp) {}, pods, "abc", "k3d-z", "storefront-zoob", "another namespace"},
		{"baseline moved", func(s *cleanStamp) {}, pods, "def", "k3d-z", "storefront-zoo", "baseline commit"},
		{"baseline unknown", func(s *cleanStamp) {}, pods, "", "k3d-z", "storefront-zoo", "baseline commit"},
		{"too old", func(s *cleanStamp) { s.At = now.Add(-3 * time.Hour) }, pods, "abc", "k3d-z", "storefront-zoo", "old"},
		{"exactly max age is still usable", func(s *cleanStamp) { s.At = now.Add(-age) }, pods, "abc", "k3d-z", "storefront-zoo", ""},
		{"future", func(s *cleanStamp) { s.At = now.Add(time.Hour) }, pods, "abc", "k3d-z", "storefront-zoo", "future"},
		{"pod replaced", func(s *cleanStamp) {}, []string{"api-1/u1", "web-2/u9"}, "abc", "k3d-z", "storefront-zoo", "gone [web-1], new [web-2]"},
		{"pod added", func(s *cleanStamp) {}, []string{"api-1/u1", "web-1/u2", "x-1/u3"}, "abc", "k3d-z", "storefront-zoo", "new [x-1]"},
		{"same name new uid", func(s *cleanStamp) {}, []string{"api-1/u1", "web-1/uNEW"}, "abc", "k3d-z", "storefront-zoo", "gone [web-1], new [web-1]"},
		{"pod gone", func(s *cleanStamp) {}, []string{"api-1/u1"}, "abc", "k3d-z", "storefront-zoo", "gone [web-1]"},
	}
	for _, c := range cases {
		var st *cleanStamp
		if c.mut != nil {
			st = baseStamp(now)
			c.mut(st)
		}
		got := stampVerdict(st, now, age, c.cl, c.ns, c.base, c.pods)
		if c.want == "" && got != "" || c.want != "" && !strings.Contains(got, c.want) {
			t.Errorf("%s: got %q, want containing %q", c.name, got, c.want)
		}
	}
}

func TestParsePodSet(t *testing.T) {
	out := strings.Join([]string{
		"api-1 u1 ReplicaSet  0:true;",
		"web-1 u2 ReplicaSet  0:true;",
		"report-1 u3 Job  0:false;",                        // Job pods are ignored whatever they are doing
		"worker-1 u4 ReplicaSet  2:true;",                  // restarted
		"postgres-1 u5 ReplicaSet  0:false;",               // not ready
		"old-1 u6 ReplicaSet 2026-12-11T03:00:00Z 0:true;", // going away
		"two-1 u7 ReplicaSet  0:true;0:true;",              // two containers, both fine
		"two-2 u8 ReplicaSet  0:true;1:true;",              // second container restarted
		"",
	}, "\n")
	pods, restless, err := parsePodSet(out)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(pods, ","); got != "api-1/u1,old-1/u6,postgres-1/u5,two-1/u7,two-2/u8,web-1/u2,worker-1/u4" {
		t.Errorf("pods = %s", got)
	}
	want := []string{"worker-1 (2:true)", "postgres-1 (0:false)", "old-1 (terminating)", "two-2 (1:true)"}
	if strings.Join(restless, "|") != strings.Join(want, "|") {
		t.Errorf("restless = %v, want %v", restless, want)
	}
}

func TestStampRoundTripAndDrop(t *testing.T) {
	r := &runner{work: t.TempDir(), ns: "storefront-zoo"}
	if r.readStamp() != nil {
		t.Fatal("a stamp from nowhere")
	}
	r.dropStamp() // idempotent on nothing
	// a stamp that is not JSON is no stamp
	if err := writeFileForTest(r.stampPath(), "{not json"); err != nil {
		t.Fatal(err)
	}
	if r.readStamp() != nil {
		t.Fatal("garbage read as a stamp")
	}
	st := baseStamp(time.Now())
	if err := writeFileForTest(r.stampPath(), mustJSON(st)); err != nil {
		t.Fatal(err)
	}
	if got := r.readStamp(); got == nil || got.Baseline != "abc" || len(got.Pods) != 2 {
		t.Fatalf("round trip: %+v", got)
	}
	r.dropStamp()
	if r.readStamp() != nil {
		t.Fatal("stamp survived dropStamp")
	}
	// one stamp per namespace: another lane's stamp is untouched
	r2 := &runner{work: r.work, ns: "storefront-zoob"}
	if r.stampPath() == r2.stampPath() {
		t.Fatal("lanes share a stamp file")
	}
}

func TestSkipEnabledAndMaxAge(t *testing.T) {
	for v, want := range map[string]bool{"": false, "off": false, "0": false, "on": true, "1": true, "TRUE": true, "yes": true, "maybe": false} {
		t.Setenv("ZOO_RESET_SKIP", v)
		if skipEnabled() != want {
			t.Errorf("ZOO_RESET_SKIP=%q: enabled=%v", v, !want)
		}
	}
	t.Setenv("ZOO_RESET_SKIP_MAX_AGE", "")
	if skipMaxAge() != 5*time.Minute {
		t.Error("default max age")
	}
	t.Setenv("ZOO_RESET_SKIP_MAX_AGE", "30m")
	if skipMaxAge() != 30*time.Minute {
		t.Error("max age 30m")
	}
	t.Setenv("ZOO_RESET_SKIP_MAX_AGE", "-5m")
	if skipMaxAge() != 5*time.Minute {
		t.Error("a negative max age must fall back to the default")
	}
	t.Setenv("ZOO_RESET_SKIP_MAX_AGE", "garbage")
	if skipMaxAge() != 5*time.Minute {
		t.Error("garbage max age must fall back to the default")
	}
}

func writeFileForTest(p, s string) error { return os.WriteFile(p, []byte(s), 0o644) }

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func TestDiffSummary(t *testing.T) {
	d := "diff -u -N /tmp/LIVE/apps.v1.Deployment.ns.web /tmp/MERGED/apps.v1.Deployment.ns.web\n--- /tmp/LIVE/x\n+++ /tmp/MERGED/x\n@@ -1,3 +1,3 @@\n context\n-  replicas: 3\n+  replicas: 2\n context2\n"
	if got := diffSummary(d, 100); got != "-  replicas: 3 | +  replicas: 2" && got != "-replicas: 3 | +replicas: 2" {
		t.Errorf("summary %q", got)
	}
	if got := diffSummary(strings.Repeat("+x\n", 500), 20); len(got) > 24 || !strings.HasSuffix(got, "…") {
		t.Errorf("not cut: %q", got)
	}
	if diffSummary("", 10) != "" {
		t.Error("empty diff")
	}
}

func TestPhaseTimer(t *testing.T) {
	p := newPhaseTimer()
	time.Sleep(60 * time.Millisecond)
	p.mark("a")
	p.mark("b")
	ps := p.list()
	if len(ps) != 2 || ps[0].Name != "a" || ps[0].Sec < 0.05 || ps[1].Sec > 0.05 {
		t.Fatalf("%+v", ps)
	}
	if got := phasesString(ps); got != "a="+fmt.Sprintf("%.1f", ps[0].Sec) {
		t.Errorf("only parts of 0.05 s and more are listed: %q", got)
	}
	if phasesString(nil) != "-" {
		t.Error("empty")
	}
	ps[0].Name = "x"
	if p.list()[0].Name != "a" {
		t.Error("list must return a copy")
	}
}

func TestQuietTimes(t *testing.T) {
	t.Setenv("ZOO_RESET_QUIET_POLL", "")
	t.Setenv("ZOO_RESET_QUIET_CONFIRM", "")
	if p, c := quietTimes(); p != 20*time.Second || c != 20*time.Second {
		t.Errorf("defaults (the old timing) %v %v", p, c)
	}
	t.Setenv("ZOO_RESET_QUIET_POLL", "5s")
	t.Setenv("ZOO_RESET_QUIET_CONFIRM", "15s")
	if p, c := quietTimes(); p != 5*time.Second || c != 15*time.Second {
		t.Errorf("the finer timing %v %v", p, c)
	}
	t.Setenv("ZOO_RESET_QUIET_POLL", "nonsense")
	t.Setenv("ZOO_RESET_QUIET_CONFIRM", "-3s")
	if p, c := quietTimes(); p != 20*time.Second || c != 20*time.Second {
		t.Errorf("bad values must fall back to the defaults: %v %v", p, c)
	}
}
