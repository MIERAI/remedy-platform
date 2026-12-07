package dbstate

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
	"gopkg.in/yaml.v3"
)

var t0 = time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)

// fake: answers by the metric the query names (the longest matching key wins), records the query times.
type fake struct {
	by    map[string][]prometheus.Sample
	err   error
	calls []string
	times []time.Time
}

func (f *fake) Vector(_ context.Context, expr string, at time.Time) ([]prometheus.Sample, error) {
	f.calls, f.times = append(f.calls, expr), append(f.times, at)
	if f.err != nil {
		return nil, f.err
	}
	best := ""
	for k := range f.by {
		if strings.HasPrefix(expr, k) && len(k) > len(best) {
			best = k
		}
	}
	return f.by[best], nil
}

func sm(v float64, kv ...string) prometheus.Sample {
	l := map[string]string{}
	for i := 0; i+1 < len(kv); i += 2 {
		l[kv[i]] = kv[i+1]
	}
	return prometheus.Sample{Labels: l, Value: v}
}

func healthy() *fake {
	return &fake{by: map[string][]prometheus.Sample{
		"count({__name__": {sm(40)},
		"bottomk(5, remedy_pg_sequence_remaining_ratio": {sm(0.97, "schema", "public", "sequence", "orders_id_seq")},
		"count(remedy_pg_constraint_info":               {sm(6)},
		"count(remedy_pg_trigger_info":                  {sm(2)},
		"sum(increase(pg_stat_database_xact_rollback":   {sm(0)},
		"sum(increase(pg_stat_database_deadlocks":       {sm(0)},
	}}
}

func enrich(t *testing.T, f *fake, ns string) contract.Symptom {
	t.Helper()
	p := &Provider{Src: f}
	s := contract.Symptom{StartsAt: t0, Target: contract.Target{Kind: "k8s-workload", Namespace: ns, Name: "api", Labels: map[string]string{"keep": "1"}}}
	if err := p.Enrich(context.Background(), &s); err != nil {
		t.Fatal(err)
	}
	if s.Target.Labels["keep"] != "1" {
		t.Fatalf("labels lost: %v", s.Target.Labels)
	}
	return s
}

func TestHealthyDatabaseAddsNoText(t *testing.T) {
	s := enrich(t, healthy(), "shop")
	if txt, ok := s.Annotations[AnnotationState]; ok {
		t.Fatalf("healthy database got a document:\n%s", txt)
	}
	l := s.Target.Labels
	if l[LabelSeen] != "1" || l[LabelLockWaiters] != "0" || l[LabelSeqMinRemain] != "0.97" || l[LabelSeqLow] != "0" ||
		l[LabelConsAdded] != "0" || l[LabelTrigRemoved] != "0" || l[LabelRollbacks] != "0" {
		t.Fatalf("labels %v", l)
	}
}

func TestNoExporterLeavesLabelsEmptyAndSavesQueries(t *testing.T) {
	f := &fake{by: map[string][]prometheus.Sample{}}
	s := enrich(t, f, "shop")
	if len(f.calls) != 2 { // is there an exporter now? was there one within the baseline window?
		t.Errorf("%d queries without an exporter: %v", len(f.calls), f.calls)
	}
	for k, v := range s.Target.Labels {
		if strings.HasPrefix(k, "remedy_db_") && v != "" {
			t.Errorf("%s=%q without data", k, v)
		}
	}
	if _, ok := s.Annotations[AnnotationState]; ok {
		t.Error("document without data")
	}
	if _, ok := s.Target.Labels[LabelSeen]; !ok {
		t.Error("label missing (rules read it as empty)")
	}
}

func TestLocksAndIdleInTransaction(t *testing.T) {
	f := healthy()
	f.by["topk(5, remedy_pg_lock_wait_seconds"] = []prometheus.Sample{
		sm(12, "datname", "app", "relation", "orders", "blocked_query", "UPDATE orders SET status = 'x' WHERE id = 42", "blocking_state", "idle in transaction", "blocking_query", "SELECT 1 password=hunter2"),
		sm(95, "datname", "app", "relation", "orders", "blocked_query", "DELETE FROM orders", "blocking_state", "idle in transaction", "blocking_query", "BEGIN"),
	}
	f.by["max(pg_stat_activity_max_tx_duration"] = []prometheus.Sample{sm(1800)}
	f.by["topk(5, remedy_pg_long_tx_seconds"] = []prometheus.Sample{sm(1800, "datname", "app", "state", "idle in transaction", "application_name", "legacy-worker", "query", "BEGIN")}
	txt := enrich(t, f, "shop").Annotations[AnnotationState]
	for _, want := range []string{"a session waits 1m35s for a lock on orders in app", "held by a session that is idle in transaction",
		"waits 12s", "'?'", "password=***", "oldest session \"idle in transaction\" is 30m0s old", "transaction open for 30m0s", "legacy-worker"} {
		if !strings.Contains(txt, want) {
			t.Errorf("missing %q in:\n%s", want, txt)
		}
	}
	if strings.Contains(txt, "hunter2") || strings.Contains(txt, "status = 'x'") {
		t.Errorf("literal / secret leaked:\n%s", txt)
	}
	l := enrich(t, f, "shop").Target.Labels
	if l[LabelLockWaiters] != "2" || l[LabelLockWaitMax] != "95" || l[LabelLongTx] != "1" || l[LabelIdleInTxSecs] != "1800" {
		t.Errorf("labels %v", l)
	}
	// the longest wait first
	if strings.Index(txt, "1m35s") > strings.Index(txt, "waits 12s") {
		t.Errorf("order:\n%s", txt)
	}
}

func TestSequenceLowAndOnlyLowIsListed(t *testing.T) {
	f := healthy()
	f.by["bottomk(5, remedy_pg_sequence_remaining_ratio"] = []prometheus.Sample{
		sm(0.5, "schema", "public", "sequence", "ok_seq"), sm(0.0004, "schema", "public", "sequence", "orders_id_seq")}
	s := enrich(t, f, "shop")
	txt := s.Annotations[AnnotationState]
	if !strings.Contains(txt, "sequence public.orders_id_seq has 0.0% of its range left") || strings.Contains(txt, "ok_seq") {
		t.Fatalf("text:\n%s", txt)
	}
	if l := s.Target.Labels; l[LabelSeqMinRemain] != "0" && l[LabelSeqMinRemain] != "0.0004" || l[LabelSeqLow] != "1" {
		t.Errorf("labels %v", l)
	}
}

func TestConstraintAndTriggerBaselineDifference(t *testing.T) {
	f := healthy()
	f.by["remedy_pg_constraint_info{namespace=\"shop\"} unless"] = []prometheus.Sample{sm(1, "table", "orders", "name", "orders_amount_check", "type", "c")}
	f.by["remedy_pg_trigger_info{namespace=\"shop\"} offset 2h unless"] = []prometheus.Sample{sm(1, "table", "orders", "name", "audit_trg")}
	s := enrich(t, f, "shop")
	txt := s.Annotations[AnnotationState]
	if !strings.Contains(txt, "constraints that did not exist 2h0m0s earlier: orders.orders_amount_check") ||
		!strings.Contains(txt, "triggers that existed 2h0m0s earlier and are gone: orders.audit_trg") {
		t.Fatalf("text:\n%s", txt)
	}
	// the added-query matches the "added" key only: gone queries start with the metric then offset
	l := s.Target.Labels
	if l[LabelConsAdded] != "1" || l[LabelConsRemoved] != "0" || l[LabelTrigAdded] != "0" || l[LabelTrigRemoved] != "1" {
		t.Errorf("labels %v", l)
	}
}

func TestNoBaselineMeansUnknownNotEverythingAdded(t *testing.T) {
	f := healthy()
	delete(f.by, "count(remedy_pg_constraint_info")
	f.by["remedy_pg_constraint_info{namespace=\"shop\"} unless"] = []prometheus.Sample{sm(1, "table", "orders", "name", "a", "type", "c")}
	s := enrich(t, f, "shop")
	if l := s.Target.Labels; l[LabelConsAdded] != "" || l[LabelConsRemoved] != "" || l[LabelTrigAdded] != "0" {
		t.Fatalf("labels %v", l)
	}
	if _, ok := s.Annotations[AnnotationState]; ok {
		t.Fatalf("document from an unknown baseline:\n%s", s.Annotations[AnnotationState])
	}
}

func TestBoundsAndDeadlocks(t *testing.T) {
	f := healthy()
	var locks []prometheus.Sample
	for i := 0; i < MaxRows+4; i++ {
		locks = append(locks, sm(float64(i+1), "datname", "app", "relation", "r", "blocked_query", strings.Repeat("select ", 100), "blocking_state", "active", "blocking_query", "x"))
	}
	f.by["topk(5, remedy_pg_lock_wait_seconds"] = locks
	var add []prometheus.Sample
	for i := 0; i < MaxRows+3; i++ {
		add = append(add, sm(1, "table", "t", "name", strings.Repeat("n", i+1)))
	}
	f.by["remedy_pg_constraint_info{namespace=\"shop\"} unless"] = add
	f.by["sum(increase(pg_stat_database_deadlocks"] = []prometheus.Sample{sm(3)}
	txt := enrich(t, f, "shop").Annotations[AnnotationState]
	if strings.Count(txt, "a session waits") != MaxRows || !strings.Contains(txt, "+4 more waiting sessions") || !strings.Contains(txt, "(+3 more)") {
		t.Fatalf("not bounded:\n%s", txt)
	}
	if !strings.Contains(txt, "3 deadlocks") {
		t.Errorf("deadlocks:\n%s", txt)
	}
	for _, line := range strings.Split(txt, "\n") {
		if strings.Contains(line, "a session waits") && len(line) > 420 {
			t.Errorf("line of %d chars", len(line))
		}
	}
}

func TestQueriesAreFixedAndSelectorConfigurable(t *testing.T) {
	f := healthy()
	p := &Provider{Src: f, Selector: `cluster="a",namespace="$namespace"`, Baseline: 90 * time.Minute, Window: 5 * time.Minute}
	s := contract.Symptom{StartsAt: t0, Annotations: map[string]string{contract.AnnotationEvalAt: t0.Add(2 * time.Minute).Format(time.RFC3339)},
		Target: contract.Target{Namespace: "shop"}}
	if err := p.Enrich(context.Background(), &s); err != nil {
		t.Fatal(err)
	}
	all := strings.Join(f.calls, "\n")
	for _, want := range []string{`cluster="a",namespace="shop"`, "offset 90m", "[5m]"} {
		if !strings.Contains(all, want) {
			t.Errorf("missing %q in\n%s", want, all)
		}
	}
	for _, tm := range f.times {
		if !tm.Equal(t0.Add(2 * time.Minute)) {
			t.Fatalf("queried at %v, want the evaluation time", tm)
		}
	}
}

func TestErrorsAndSkippedTargets(t *testing.T) {
	p := &Provider{Src: &fake{err: errors.New("down")}}
	s := contract.Symptom{StartsAt: t0, Target: contract.Target{Namespace: "shop"}}
	if err := p.Enrich(context.Background(), &s); err == nil {
		t.Fatal("source error swallowed")
	}
	f := healthy()
	for _, s := range []contract.Symptom{{StartsAt: t0}, {Target: contract.Target{Namespace: "shop"}}, {StartsAt: t0, Target: contract.Target{Namespace: "Bad NS"}}} {
		if err := (&Provider{Src: f}).Enrich(context.Background(), &s); err != nil || len(f.calls) != 0 || s.Target.Labels != nil {
			t.Fatalf("not skipped: %v %v", err, f.calls)
		}
	}
}

// The exporter queries shipped in deploy/ must produce every series and label the provider reads.
func TestShippedExporterQueriesMatchTheProvider(t *testing.T) {
	raw, err := os.ReadFile("../../../deploy/postgres-exporter-queries.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]struct {
		Query   string                         `yaml:"query"`
		Metrics []map[string]map[string]string `yaml:"metrics"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	have := map[string]map[string]bool{} // series name → labels
	for prefix, q := range doc {
		if !strings.Contains(strings.ToUpper(q.Query), "SELECT") || strings.ContainsAny(strings.ToUpper(q.Query), ";") {
			t.Errorf("%s: not a single SELECT", prefix)
		}
		labels := map[string]bool{}
		for _, m := range q.Metrics {
			for col, def := range m {
				if def["usage"] == "LABEL" {
					labels[col] = true
				}
			}
		}
		for _, m := range q.Metrics {
			for col, def := range m {
				if def["usage"] == "GAUGE" {
					have[prefix+"_"+col] = labels
				}
			}
		}
	}
	for series, labels := range map[string][]string{
		"remedy_pg_lock_wait_seconds":        {"datname", "relation", "blocked_query", "blocking_state", "blocking_query"},
		"remedy_pg_long_tx_seconds":          {"datname", "state", "application_name", "query"},
		"remedy_pg_sequence_remaining_ratio": {"schema", "sequence"},
		"remedy_pg_constraint_info":          {"table", "name", "type", "def"},
		"remedy_pg_trigger_info":             {"table", "name", "def"},
		"remedy_pg_rule_info":                {"table", "name", "def"},
	} {
		got, ok := have[series]
		if !ok {
			t.Errorf("series %s is not produced", series)
			continue
		}
		for _, l := range labels {
			if !got[l] {
				t.Errorf("%s lacks label %s", series, l)
			}
		}
	}
}

// The series are compared on the object's own labels: the exporter's instance / pod labels change with its pod and
// must not make every constraint look removed and re-added (v5: "3 added, 3 removed" in every incident).
func TestBaselineQueriesMatchOnTheObjectsOwnLabels(t *testing.T) {
	q := (&Provider{}).Queries("shop")
	for _, k := range []string{"cons_add", "cons_gone", "trig_add", "trig_gone", "rule_add", "rule_gone"} {
		if !strings.Contains(q[k], "unless on(table, name, def)") {
			t.Errorf("%s: %s", k, q[k])
		}
	}
	if !strings.HasPrefix(q["cons_gone"], `remedy_pg_constraint_info{namespace="shop"} offset 2h unless`) {
		t.Errorf("cons_gone: %s", q["cons_gone"])
	}
}

// The same name in both lists = re-created with another definition; only one side = added / gone.
func TestRecreatedObjects(t *testing.T) {
	f := healthy()
	f.by["remedy_pg_constraint_info{namespace=\"shop\"} unless"] = []prometheus.Sample{
		sm(1, "table", "orders", "name", "orders_amount_check", "def", "bbbb"), sm(1, "table", "orders", "name", "new_fk", "def", "1111")}
	f.by["remedy_pg_constraint_info{namespace=\"shop\"} offset 2h unless"] = []prometheus.Sample{
		sm(1, "table", "orders", "name", "orders_amount_check", "def", "aaaa"), sm(1, "table", "orders", "name", "old_uq", "def", "2222")}
	f.by["count(remedy_pg_rule_info"] = []prometheus.Sample{sm(0)} // rules had no series at the baseline: unknown
	s := enrich(t, f, "shop")
	txt := s.Annotations[AnnotationState]
	for _, want := range []string{"constraints that did not exist 2h0m0s earlier: orders.new_fk", "existed 2h0m0s earlier and are gone: orders.old_uq",
		"re-created with another definition: orders.orders_amount_check"} {
		if !strings.Contains(txt, want) {
			t.Errorf("missing %q in\n%s", want, txt)
		}
	}
	l := s.Target.Labels
	if l[LabelConsAdded] != "1" || l[LabelConsRemoved] != "1" || l[LabelConsChanged] != "1" || l[LabelRuleAdded] != "" {
		t.Errorf("labels %v", l)
	}
}

// A rewrite rule that appeared (a rule can turn every UPDATE into a no-op) is listed like a constraint.
func TestRuleAdded(t *testing.T) {
	f := healthy()
	f.by["count(remedy_pg_rule_info"] = []prometheus.Sample{sm(1)}
	f.by["remedy_pg_rule_info{namespace=\"shop\"} unless"] = []prometheus.Sample{sm(1, "table", "public.orders", "name", "orders_freeze", "def", "cafe")}
	s := enrich(t, f, "shop")
	if txt := s.Annotations[AnnotationState]; !strings.Contains(txt, "[remedy_pg_rule_info] rules that did not exist 2h0m0s earlier: public.orders.orders_freeze") {
		t.Fatalf("text:\n%s", txt)
	}
	if l := s.Target.Labels; l[LabelRuleAdded] != "1" || l[LabelRuleRemoved] != "0" || l[LabelRuleChanged] != "0" {
		t.Errorf("labels %v", l)
	}
}

// No series now but series within the baseline window: the exporter is down or stuck behind a lock. Said explicitly
// (db metrics unavailable), never read as a healthy database; never invented when there never was an exporter.
func TestMetricsUnavailable(t *testing.T) {
	f := &fake{by: map[string][]prometheus.Sample{"count(last_over_time(": {sm(12)}}}
	s := enrich(t, f, "shop")
	txt := s.Annotations[AnnotationState]
	if !strings.Contains(txt, "db metrics unavailable") || !strings.Contains(txt, "not the same as a healthy database") || len(f.calls) != 2 {
		t.Fatalf("text:\n%s\ncalls %v", txt, f.calls)
	}
	if l := s.Target.Labels; l[LabelUnavailable] != "1" || l[LabelSeen] != "" || l[LabelLockWaiters] != "" {
		t.Errorf("labels %v", l)
	}
	// never an exporter: no document, no label
	s = enrich(t, &fake{by: map[string][]prometheus.Sample{}}, "shop")
	if _, ok := s.Annotations[AnnotationState]; ok || s.Target.Labels[LabelUnavailable] != "" {
		t.Errorf("unavailable without a past: %v", s.Target.Labels)
	}
}

// The rollback count comes with the usual level a baseline earlier (a reset or a batch job leaves hundreds).
func TestRollbacksWithBaseline(t *testing.T) {
	f := healthy()
	f.by["sum(increase(pg_stat_database_xact_rollback{namespace=\"shop\"}[10m] offset"] = []prometheus.Sample{sm(310)}
	f.by["sum(increase(pg_stat_database_xact_rollback{namespace=\"shop\"}[10m]))"] = []prometheus.Sample{sm(340)}
	f.by["sum(increase(pg_stat_database_deadlocks"] = []prometheus.Sample{sm(1)}
	txt := enrich(t, f, "shop").Annotations[AnnotationState]
	if !strings.Contains(txt, "340 rolled-back transactions (constraint violations are among them) — the same window 2h0m0s earlier: 310, 1 deadlocks") {
		t.Fatalf("text:\n%s", txt)
	}
}
