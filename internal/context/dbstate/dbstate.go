// Package dbstate: a port.ContextProvider that gives the diagnoser the database-internal facts the fault zoo's
// held-out set kept hiding (design: research evidence PR-B): who waits for a lock and who holds it, transactions
// that stay open (idle in transaction), a sequence close to its maximum, constraints and triggers that appeared or
// disappeared since a baseline, and rolled-back transactions / deadlocks.
//
// The platform never connects to the database. The facts come from PromQL over a postgres-exporter (default
// metrics plus the custom queries in deploy/postgres-exporter-queries.yaml) through an existing prometheus source:
// they are metrics (so the rule "logs cannot stand alone" is met, and the model can re-check any of them with a
// PromQL claim), and a replay over a TSDB copy that holds them gets the same answer. Read-only: instant queries
// only; the exporter's role needs pg_monitor and nothing else.
//
// Metrics (custom ones are named remedy_pg_*):
//
//	remedy_pg_lock_wait_seconds{datname,relation,blocked_query,blocking_state,blocking_query}   one series per waiting session
//	remedy_pg_long_tx_seconds{datname,state,application_name,query}                             open transactions older than 30s
//	remedy_pg_sequence_remaining_ratio{schema,sequence}                                         1 - last_value / max_value
//	remedy_pg_constraint_info{table,name,type,def}  = 1   remedy_pg_trigger_info{table,name,enabled,def} = 1
//	remedy_pg_rule_info{table,name,def} = 1             (def: a short hash of the object's definition)
//	pg_stat_activity_max_tx_duration{state}, pg_stat_database_xact_rollback, pg_stat_database_deadlocks   (stock)
//
// Constraints / triggers / rules "since the baseline" = present now and absent Baseline ago (added), or the reverse
// (removed). An object is its (table, name, definition hash): the series are matched on those labels alone (the
// exporter's own labels — instance, pod, job — change whenever its pod is replaced and must not make every object look
// removed and re-added), and one that is both gone and added under the same name was re-created with another
// definition (recreated). With no series at the baseline (exporter down, new install) the difference is unknown
// ("" label), never "everything was added". With no series now but series within the baseline window the metrics are
// unavailable (the exporter is down or stuck behind a lock): said explicitly, never read as "nothing wrong".
//
// Output: target labels (Label*; "" = no data, rules do not match) and the annotation AnnotationState (document
// db_state), only when something is abnormal. Bounds: at most MaxRows rows per section, every query text cut to
// QueryLen characters with quoted literals replaced and credential-looking values redacted.
package dbstate

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

// AnnotationState: the abnormal database facts as text (document db_state).
const AnnotationState = "remedy.db_state"

// Target labels. "" = no data (no exporter series), else numbers.
const (
	LabelSeen         = "remedy_db_seen"                // 1 = the exporter's series exist for this namespace
	LabelLockWaiters  = "remedy_db_lock_waiters"        // sessions waiting for a lock
	LabelLockWaitMax  = "remedy_db_lock_wait_max_secs"  // longest wait
	LabelLongTx       = "remedy_db_long_tx"             // open transactions older than the exporter's threshold
	LabelIdleInTxSecs = "remedy_db_idle_in_tx_secs"     // age of the oldest "idle in transaction" session
	LabelSeqMinRemain = "remedy_db_seq_min_remaining"   // smallest remaining ratio over all sequences (0..1, 3 digits)
	LabelSeqLow       = "remedy_db_seq_low"             // sequences with less than SeqLow remaining
	LabelConsAdded    = "remedy_db_constraints_added"   // constraints new since the baseline ("" = no baseline)
	LabelConsRemoved  = "remedy_db_constraints_removed" // constraints gone since the baseline
	LabelTrigAdded    = "remedy_db_triggers_added"
	LabelTrigRemoved  = "remedy_db_triggers_removed"
	LabelConsChanged  = "remedy_db_constraints_recreated" // constraints that exist under the same name with another definition
	LabelTrigChanged  = "remedy_db_triggers_recreated"
	LabelRuleAdded    = "remedy_db_rules_added" // rewrite rules (a rule can turn every UPDATE into a no-op)
	LabelRuleRemoved  = "remedy_db_rules_removed"
	LabelRuleChanged  = "remedy_db_rules_recreated"
	LabelUnavailable  = "remedy_db_metrics_unavailable" // 1 = the exporter's series existed within the baseline window and are gone now
	LabelRollbacks    = "remedy_db_rollbacks"           // rolled-back transactions in the window (constraint violations are among them)
	LabelDeadlocks    = "remedy_db_deadlocks"           // deadlocks in the window
)

// Defaults and bounds.
const (
	DefaultSelector = `namespace="$namespace"`
	DefaultBaseline = 2 * time.Hour
	DefaultWindow   = 10 * time.Minute
	DefaultSeqLow   = 0.2              // less than 20% of a sequence left is worth saying
	IdleInTxNotable = 60 * time.Second // an idle-in-transaction session older than this
	MaxRows         = 5
	QueryLen        = 120
)

// Vectorer: instant vector queries with labels (prometheus.Source).
type Vectorer interface {
	Vector(ctx context.Context, expr string, at time.Time) ([]prometheus.Sample, error)
}

// Provider: see the package doc. Zero values mean the defaults.
type Provider struct {
	Src Vectorer
	// Selector: label matchers that pick the exporter's series; $namespace = the symptom target's namespace.
	// Default namespace="$namespace" (the exporter runs next to the database).
	Selector string
	Baseline time.Duration // constraints / triggers are compared with this long before
	Window   time.Duration // rollbacks / deadlocks are counted over this window
	SeqLow   float64
}

var dnsRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$`)

// Facts: everything Collect found. A nil pointer / empty slice = no data for that fact.
type Facts struct {
	At       time.Time
	Seen     bool
	Locks    []LockWait
	LongTx   []LongTx
	IdleMax  *float64 // seconds
	Seqs     []Seq    // lowest remaining first
	SeqMin   *float64
	ConsAdd  []string // table.name: new since the baseline
	ConsGone []string // … gone since the baseline
	ConsRe   []string // … there before and now, with another definition (recreated)
	TrigAdd  []string
	TrigGone []string
	TrigRe   []string
	RuleAdd  []string
	RuleGone []string
	RuleRe   []string
	ConsBase bool // the baseline had constraint series
	TrigBase bool
	RuleBase bool
	// Unavailable: no series now, but there were some within the baseline window (the exporter is down, or its
	// queries wait behind a lock): the database cannot be read, which is not the same as healthy.
	Unavailable bool
	Rollback    *float64
	// RollbackBase: the same window a baseline earlier — the usual level (a harness or a batch job leaves hundreds).
	RollbackBase *float64
	Deadlock     *float64
	Baseline     time.Duration
	Window       time.Duration
	SeqLow       float64
}

// LockWait: one session waiting for a lock and what holds it.
type LockWait struct {
	DB, Relation, Blocked, BlockingState, Blocking string
	Seconds                                        float64
}

// LongTx: one open transaction.
type LongTx struct {
	DB, State, App, Query string
	Seconds               float64
}

// Seq: one sequence and the share of it that is left.
type Seq struct {
	Name      string
	Remaining float64
}

func or[T comparable](v, d T) T {
	var zero T
	if v == zero {
		return d
	}
	return v
}

// at: when the facts are read — the evaluation time when it is later than the symptom start (the lock is usually
// still held then), else the start. Fixed per symptom, so a replay gets the same answer.
func at(s contract.Symptom) time.Time {
	if ev := contract.EvalAt(s); ev.After(s.StartsAt) {
		return ev
	}
	return s.StartsAt
}

// Enrich implements port.ContextProvider. Targets without a namespace are left alone.
func (p *Provider) Enrich(ctx context.Context, s *contract.Symptom) error {
	ns := s.Target.Namespace
	if ns == "" || !dnsRe.MatchString(ns) || s.StartsAt.IsZero() {
		return nil
	}
	f, err := p.Collect(ctx, ns, at(*s))
	if err != nil {
		return fmt.Errorf("dbstate: %w", err)
	}
	labels := make(map[string]string, len(s.Target.Labels)+13)
	for k, v := range s.Target.Labels {
		labels[k] = v
	}
	for k, v := range f.Labels() {
		labels[k] = v
	}
	s.Target.Labels = labels
	ann := make(map[string]string, len(s.Annotations)+1)
	for k, v := range s.Annotations {
		ann[k] = v
	}
	delete(ann, AnnotationState)
	if f.Notable() {
		ann[AnnotationState] = f.Text(ns)
	}
	s.Annotations = ann
	return nil
}

func (p *Provider) selector(ns string) string {
	return strings.ReplaceAll(or(p.Selector, DefaultSelector), "$namespace", ns)
}

// Queries: the PromQL the provider runs for a namespace (exported for tests, docs and the diagnoser's re-checks).
func (p *Provider) Queries(ns string) map[string]string {
	sel := p.selector(ns)
	base, win := promDuration(or(p.Baseline, DefaultBaseline)), promDuration(or(p.Window, DefaultWindow))
	cons := "remedy_pg_constraint_info{" + sel + "}"
	trig := "remedy_pg_trigger_info{" + sel + "}"
	rule := "remedy_pg_rule_info{" + sel + "}"
	// match on the object's own labels only: the exporter's instance / pod / job labels change with its pod
	const on = "on(table, name, def)"
	return map[string]string{
		"seen":           fmt.Sprintf(`count({__name__=~"remedy_pg_.+|pg_stat_database_xact_rollback",%s})`, sel),
		"seen_before":    fmt.Sprintf(`count(last_over_time({__name__=~"remedy_pg_.+|pg_stat_database_xact_rollback",%s}[%s]))`, sel, base),
		"locks":          fmt.Sprintf(`topk(%d, remedy_pg_lock_wait_seconds{%s})`, MaxRows, sel),
		"longtx":         fmt.Sprintf(`topk(%d, remedy_pg_long_tx_seconds{%s})`, MaxRows, sel),
		"idle":           fmt.Sprintf(`max(pg_stat_activity_max_tx_duration{%s,state="idle in transaction"})`, sel),
		"seq":            fmt.Sprintf(`bottomk(%d, remedy_pg_sequence_remaining_ratio{%s})`, MaxRows, sel),
		"cons_add":       fmt.Sprintf(`%s unless %s %s offset %s`, cons, on, cons, base),
		"cons_gone":      fmt.Sprintf(`%s offset %s unless %s %s`, cons, base, on, cons),
		"cons_base":      fmt.Sprintf(`count(%s offset %s)`, cons, base),
		"trig_add":       fmt.Sprintf(`%s unless %s %s offset %s`, trig, on, trig, base),
		"trig_gone":      fmt.Sprintf(`%s offset %s unless %s %s`, trig, base, on, trig),
		"trig_base":      fmt.Sprintf(`count(%s offset %s)`, trig, base),
		"rule_add":       fmt.Sprintf(`%s unless %s %s offset %s`, rule, on, rule, base),
		"rule_gone":      fmt.Sprintf(`%s offset %s unless %s %s`, rule, base, on, rule),
		"rule_base":      fmt.Sprintf(`count(%s offset %s)`, rule, base),
		"rollbacks":      fmt.Sprintf(`sum(increase(pg_stat_database_xact_rollback{%s}[%s]))`, sel, win),
		"rollbacks_base": fmt.Sprintf(`sum(increase(pg_stat_database_xact_rollback{%s}[%s] offset %s))`, sel, win, base),
		"deadlocks":      fmt.Sprintf(`sum(increase(pg_stat_database_deadlocks{%s}[%s]))`, sel, win),
	}
}

func promDuration(d time.Duration) string {
	if d%time.Hour == 0 {
		return strconv.Itoa(int(d/time.Hour)) + "h"
	}
	return strconv.Itoa(int(math.Ceil(d.Minutes()))) + "m"
}

// Collect runs the queries at one time.
func (p *Provider) Collect(ctx context.Context, ns string, t time.Time) (Facts, error) {
	q := p.Queries(ns)
	f := Facts{At: t, Baseline: or(p.Baseline, DefaultBaseline), Window: or(p.Window, DefaultWindow), SeqLow: or(p.SeqLow, DefaultSeqLow)}
	vec := func(key string) ([]prometheus.Sample, error) {
		ss, err := p.Src.Vector(ctx, q[key], t)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
		var out []prometheus.Sample
		for _, x := range ss {
			if !math.IsNaN(x.Value) && !math.IsInf(x.Value, 0) {
				out = append(out, x)
			}
		}
		return out, nil
	}
	scalar := func(key string) (*float64, error) {
		ss, err := vec(key)
		if err != nil || len(ss) == 0 {
			return nil, err
		}
		v := ss[0].Value
		return &v, nil
	}
	seen, err := scalar("seen")
	if err != nil {
		return f, err
	}
	f.Seen = seen != nil && *seen > 0
	if !f.Seen {
		// no exporter series now: nothing else can be read. Series within the baseline window mean the exporter is down
		// or stuck (its queries wait behind the very lock that is the fault): unavailable, not healthy.
		before, err := scalar("seen_before")
		if err != nil {
			return f, err
		}
		f.Unavailable = before != nil && *before > 0
		return f, nil
	}
	ss, err := vec("locks")
	if err != nil {
		return f, err
	}
	for _, x := range ss {
		l := x.Labels
		f.Locks = append(f.Locks, LockWait{DB: l["datname"], Relation: l["relation"], Blocked: clean(l["blocked_query"]),
			BlockingState: l["blocking_state"], Blocking: clean(l["blocking_query"]), Seconds: x.Value})
	}
	sort.SliceStable(f.Locks, func(i, j int) bool { return f.Locks[i].Seconds > f.Locks[j].Seconds })
	if ss, err = vec("longtx"); err != nil {
		return f, err
	}
	for _, x := range ss {
		l := x.Labels
		f.LongTx = append(f.LongTx, LongTx{DB: l["datname"], State: l["state"], App: l["application_name"], Query: clean(l["query"]), Seconds: x.Value})
	}
	sort.SliceStable(f.LongTx, func(i, j int) bool { return f.LongTx[i].Seconds > f.LongTx[j].Seconds })
	if f.IdleMax, err = scalar("idle"); err != nil {
		return f, err
	}
	if ss, err = vec("seq"); err != nil {
		return f, err
	}
	for _, x := range ss {
		f.Seqs = append(f.Seqs, Seq{Name: x.Labels["schema"] + "." + x.Labels["sequence"], Remaining: x.Value})
	}
	sort.SliceStable(f.Seqs, func(i, j int) bool { return f.Seqs[i].Remaining < f.Seqs[j].Remaining })
	if len(f.Seqs) > 0 {
		v := f.Seqs[0].Remaining
		f.SeqMin = &v
	}
	names := func(key string, fields ...string) ([]string, error) {
		ss, err := vec(key)
		if err != nil {
			return nil, err
		}
		var out []string
		for _, x := range ss {
			var parts []string
			for _, k := range fields {
				parts = append(parts, x.Labels[k])
			}
			out = append(out, clean(strings.Join(parts, ".")))
		}
		sort.Strings(out)
		return uniq(out), nil
	}
	// objects: new / gone / recreated since the baseline; "" key → the series of that kind
	objects := func(kind string, base bool) (_ bool, add, gone, re []string, err error) {
		if !base {
			return
		}
		if add, err = names(kind+"_add", "table", "name"); err != nil {
			return
		}
		if gone, err = names(kind+"_gone", "table", "name"); err != nil {
			return
		}
		add, gone, re = split(add, gone)
		return
	}
	if f.ConsBase, err = p.has(ctx, q["cons_base"], t); err != nil {
		return f, err
	}
	if _, f.ConsAdd, f.ConsGone, f.ConsRe, err = objects("cons", f.ConsBase); err != nil {
		return f, err
	}
	if f.TrigBase, err = p.has(ctx, q["trig_base"], t); err != nil {
		return f, err
	}
	if _, f.TrigAdd, f.TrigGone, f.TrigRe, err = objects("trig", f.TrigBase); err != nil {
		return f, err
	}
	// rules: usually none at all at the baseline, so their own series cannot say the exporter ran then; the
	// constraint / trigger series do (a first rule appearing is the case worth seeing)
	f.RuleBase = f.ConsBase || f.TrigBase
	if _, f.RuleAdd, f.RuleGone, f.RuleRe, err = objects("rule", f.RuleBase); err != nil {
		return f, err
	}
	if f.Rollback, err = scalar("rollbacks"); err != nil {
		return f, err
	}
	if f.RollbackBase, err = scalar("rollbacks_base"); err != nil {
		return f, err
	}
	f.Deadlock, err = scalar("deadlocks")
	return f, err
}

// split: what is only added, only gone, and in both lists (the same name with another definition: recreated).
func split(add, gone []string) (onlyAdd, onlyGone, both []string) {
	in := map[string]bool{}
	for _, g := range gone {
		in[g] = true
	}
	was := map[string]bool{}
	for _, a := range add {
		if in[a] {
			both = append(both, a)
			was[a] = true
		} else {
			onlyAdd = append(onlyAdd, a)
		}
	}
	for _, g := range gone {
		if !was[g] {
			onlyGone = append(onlyGone, g)
		}
	}
	return onlyAdd, onlyGone, both
}

func uniq(s []string) []string {
	var out []string
	for i, v := range s {
		if i == 0 || v != s[i-1] {
			out = append(out, v)
		}
	}
	return out
}

func (p *Provider) has(ctx context.Context, q string, t time.Time) (bool, error) {
	ss, err := p.Src.Vector(ctx, q, t)
	if err != nil {
		return false, err
	}
	for _, x := range ss {
		if x.Value > 0 {
			return true, nil
		}
	}
	return false, nil
}

var (
	literalRe = regexp.MustCompile(`'[^']*'`)
	secretRe  = regexp.MustCompile(`(?i)((?:password|passwd|pwd|token|secret|apikey|api_key)\s*[=:]\s*)\S+|(://[^:/@\s]+:)[^@\s]+@`)
	spaceRe   = regexp.MustCompile(`\s+`)
)

// clean: a query text / name from a metric label — whitespace folded, quoted literals replaced, credential-looking
// values redacted, cut to QueryLen characters (the exporter's SQL already does the same; this is the second line).
func clean(s string) string {
	s = spaceRe.ReplaceAllString(strings.TrimSpace(s), " ")
	s = literalRe.ReplaceAllString(s, "'?'")
	s = secretRe.ReplaceAllStringFunc(s, func(m string) string {
		sm := secretRe.FindStringSubmatch(m)
		if sm[1] != "" {
			return sm[1] + "***"
		}
		return sm[2] + "***@"
	})
	if r := []rune(s); len(r) > QueryLen {
		s = string(r[:QueryLen]) + "…"
	}
	return s
}

func fnum(v *float64) string {
	if v == nil {
		return ""
	}
	return strconv.FormatFloat(math.Round(*v*1000)/1000, 'f', -1, 64)
}

func count(n int, base bool) string {
	if !base {
		return ""
	}
	return strconv.Itoa(n)
}

// Labels: the target labels ("" = no data).
func (f Facts) Labels() map[string]string {
	out := map[string]string{LabelSeen: "", LabelLockWaiters: "", LabelLockWaitMax: "", LabelLongTx: "", LabelIdleInTxSecs: "",
		LabelSeqMinRemain: "", LabelSeqLow: "", LabelConsAdded: "", LabelConsRemoved: "", LabelTrigAdded: "", LabelTrigRemoved: "",
		LabelRollbacks: "", LabelDeadlocks: "", LabelConsChanged: "", LabelTrigChanged: "", LabelRuleAdded: "", LabelRuleRemoved: "",
		LabelRuleChanged: "", LabelUnavailable: ""}
	if !f.Seen {
		if f.Unavailable {
			out[LabelUnavailable] = "1"
		}
		return out
	}
	out[LabelSeen] = "1"
	out[LabelLockWaiters] = strconv.Itoa(len(f.Locks))
	if len(f.Locks) > 0 {
		v := f.Locks[0].Seconds
		out[LabelLockWaitMax] = fnum(&v)
	}
	out[LabelLongTx] = strconv.Itoa(len(f.LongTx))
	if f.IdleMax != nil {
		out[LabelIdleInTxSecs] = fnum(f.IdleMax)
	}
	if f.SeqMin != nil {
		low := 0
		for _, s := range f.Seqs {
			if s.Remaining < f.SeqLow {
				low++
			}
		}
		out[LabelSeqMinRemain], out[LabelSeqLow] = fnum(f.SeqMin), strconv.Itoa(low)
	}
	out[LabelConsAdded], out[LabelConsRemoved] = count(len(f.ConsAdd), f.ConsBase), count(len(f.ConsGone), f.ConsBase)
	out[LabelTrigAdded], out[LabelTrigRemoved] = count(len(f.TrigAdd), f.TrigBase), count(len(f.TrigGone), f.TrigBase)
	out[LabelConsChanged], out[LabelTrigChanged] = count(len(f.ConsRe), f.ConsBase), count(len(f.TrigRe), f.TrigBase)
	out[LabelRuleAdded], out[LabelRuleRemoved], out[LabelRuleChanged] = count(len(f.RuleAdd), f.RuleBase), count(len(f.RuleGone), f.RuleBase), count(len(f.RuleRe), f.RuleBase)
	out[LabelRollbacks], out[LabelDeadlocks] = fnum(f.Rollback), fnum(f.Deadlock)
	return out
}

func (f Facts) seqLow() []Seq {
	var out []Seq
	for _, s := range f.Seqs {
		if s.Remaining < f.SeqLow {
			out = append(out, s)
		}
	}
	return out
}

func (f Facts) idleNotable() bool { return f.IdleMax != nil && *f.IdleMax >= IdleInTxNotable.Seconds() }

// Notable: anything abnormal to tell the diagnoser. A healthy database adds no document.
func (f Facts) Notable() bool {
	if f.Unavailable {
		return true
	}
	return f.Seen && (len(f.Locks) > 0 || len(f.LongTx) > 0 || f.idleNotable() || len(f.seqLow()) > 0 ||
		len(f.ConsAdd)+len(f.ConsGone)+len(f.ConsRe)+len(f.TrigAdd)+len(f.TrigGone)+len(f.TrigRe)+len(f.RuleAdd)+len(f.RuleGone)+len(f.RuleRe) > 0 ||
		(f.Deadlock != nil && *f.Deadlock >= 1))
}

func secs(v float64) string { return (time.Duration(v) * time.Second).String() }

func list(xs []string) string {
	if len(xs) > MaxRows {
		return strings.Join(xs[:MaxRows], ", ") + fmt.Sprintf(" (+%d more)", len(xs)-MaxRows)
	}
	return strings.Join(xs, ", ")
}

// Text: the abnormal database facts for the AI (document db_state).
func (f Facts) Text(ns string) string {
	var b strings.Builder
	if f.Unavailable && !f.Seen {
		fmt.Fprintf(&b, "Database internals near namespace %s at %s: db metrics unavailable — the postgres-exporter series that existed within the last %s are gone now "+
			"(the exporter is down, or its queries wait behind a lock). Nothing can be said about locks, transactions, constraints or rules from metrics: "+
			"that is not the same as a healthy database (re-check with PromQL: count({__name__=~\"remedy_pg_.+|pg_stat_database_xact_rollback\"})).\n", ns, f.At.UTC().Format(time.RFC3339), f.Baseline)
		return b.String()
	}
	fmt.Fprintf(&b, "Database internals near namespace %s at %s (postgres-exporter metrics, read-only PromQL; only what is abnormal is listed; "+
		"re-check with PromQL: remedy_pg_lock_wait_seconds, remedy_pg_long_tx_seconds, pg_stat_activity_max_tx_duration, "+
		"remedy_pg_sequence_remaining_ratio, remedy_pg_constraint_info, remedy_pg_trigger_info, pg_stat_database_xact_rollback, pg_stat_database_deadlocks):\n",
		ns, f.At.UTC().Format(time.RFC3339))
	for i, l := range f.Locks {
		if i == MaxRows {
			fmt.Fprintf(&b, "  +%d more waiting sessions\n", len(f.Locks)-i)
			break
		}
		fmt.Fprintf(&b, "  [remedy_pg_lock_wait_seconds] a session waits %s for a lock on %s in %s: %q — held by a session that is %s: %q\n",
			secs(l.Seconds), or(l.Relation, "?"), or(l.DB, "?"), l.Blocked, or(l.BlockingState, "unknown"), l.Blocking)
	}
	for i, t := range f.LongTx {
		if i == MaxRows {
			fmt.Fprintf(&b, "  +%d more open transactions\n", len(f.LongTx)-i)
			break
		}
		fmt.Fprintf(&b, "  [remedy_pg_long_tx_seconds] transaction open for %s, state %q, application %q, in %s: %q\n",
			secs(t.Seconds), t.State, or(t.App, "?"), or(t.DB, "?"), t.Query)
	}
	if f.idleNotable() {
		fmt.Fprintf(&b, "  [pg_stat_activity_max_tx_duration] the oldest session \"idle in transaction\" is %s old (it holds its locks and blocks vacuum until it ends)\n", secs(*f.IdleMax))
	}
	for _, s := range f.seqLow() {
		fmt.Fprintf(&b, "  [remedy_pg_sequence_remaining_ratio] sequence %s has %.1f%% of its range left (inserts fail with \"nextval: reached maximum value\" when it ends)\n", s.Name, s.Remaining*100)
	}
	for _, c := range []struct {
		what, metric    string
		add, gone, same []string
	}{{"constraints", "remedy_pg_constraint_info", f.ConsAdd, f.ConsGone, f.ConsRe},
		{"triggers", "remedy_pg_trigger_info", f.TrigAdd, f.TrigGone, f.TrigRe},
		{"rules", "remedy_pg_rule_info", f.RuleAdd, f.RuleGone, f.RuleRe}} {
		if len(c.add) > 0 {
			fmt.Fprintf(&b, "  [%s] %s that did not exist %s earlier: %s\n", c.metric, c.what, f.Baseline, list(c.add))
		}
		if len(c.gone) > 0 {
			fmt.Fprintf(&b, "  [%s] %s that existed %s earlier and are gone: %s\n", c.metric, c.what, f.Baseline, list(c.gone))
		}
		if len(c.same) > 0 {
			fmt.Fprintf(&b, "  [%s] %s that existed %s earlier under the same name and were re-created with another definition: %s\n", c.metric, c.what, f.Baseline, list(c.same))
		}
	}
	if f.Rollback != nil || f.Deadlock != nil {
		fmt.Fprintf(&b, "  [pg_stat_database_xact_rollback, pg_stat_database_deadlocks] in the last %s: %s rolled-back transactions (constraint violations are among them)",
			f.Window, or(fnum(f.Rollback), "no data"))
		if f.RollbackBase != nil {
			fmt.Fprintf(&b, " — the same window %s earlier: %s", f.Baseline, fnum(f.RollbackBase))
		}
		fmt.Fprintf(&b, ", %s deadlocks\n", or(fnum(f.Deadlock), "no data"))
	}
	return b.String()
}
