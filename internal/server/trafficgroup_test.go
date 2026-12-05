package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/intake"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

type fixedEntry string

func (e fixedEntry) Entry(context.Context, string, []string, time.Time) (string, error) {
	return string(e), nil
}

func drops(ns string, names ...string) []contract.Symptom {
	var out []contract.Symptom
	for i, n := range names {
		out = append(out, sym("drop-"+ns+"-"+n, intake.KindTrafficDrop, ns, n, time.Duration(i)*30*time.Second))
	}
	return out
}

// The entry is cut: four services of a namespace lose their traffic at once → one group, diagnosed once by the
// platform (no model call), the other three held behind it and closed with it; a late drop of the same window joins.
func TestTrafficOutageGroup(t *testing.T) {
	g := newCascadeRig(t, Options{ReportOnly: true, Cascade: hold})
	ss := drops("shop", "frontend", "cart", "checkout", "ad")
	g.alert.set(ss...)
	r := g.once(t)
	if got := g.diag.diagnosed(); len(got) != 0 {
		t.Fatalf("model called for %v", got)
	}
	lead := g.state("drop-shop-frontend")
	d := lead.Diagnosis
	if d == nil || d.Rule != trafficGroupRule || d.Conclusion.Category != "no_traffic" || d.Target != nil ||
		!strings.Contains(d.Conclusion.Cause, "4 个服务(frontend, cart, checkout, ad)") || !strings.Contains(d.Conclusion.Cause, "入口不明") {
		t.Fatalf("leader diagnosis %+v", d)
	}
	if len(r.Held) != 3 {
		t.Fatalf("held %v", r.Held)
	}
	// a late drop of the same namespace and window joins the group
	late := sym("drop-shop-email", intake.KindTrafficDrop, "shop", "email", 3*time.Minute)
	g.clock.add(time.Minute)
	g.alert.set(append(ss, late)...)
	if r = g.once(t); len(r.Held) != 4 || len(g.diag.diagnosed()) != 0 {
		t.Fatalf("late: held %v diagnosed %v", r.Held, g.diag.diagnosed())
	}
	// traffic comes back: the members close with the group, never diagnosed on their own
	g.clock.add(time.Minute)
	g.alert.set(ss[0])
	g.once(t)
	for _, n := range []string{"cart", "checkout", "ad", "email"} {
		if inc := g.state("drop-shop-" + n); inc.State != StateResolved || inc.Diagnosis != nil {
			t.Fatalf("%s: %s %+v", n, inc.State, inc.Diagnosis)
		}
	}
}

// With the service graph naming the entry, the group's diagnosis targets it.
func TestTrafficOutageGroupEntry(t *testing.T) {
	g := newCascadeRig(t, Options{ReportOnly: true, Cascade: hold})
	g.s.d.TrafficEntry = fixedEntry("frontend")
	g.alert.set(drops("shop", "cart", "frontend", "checkout")...)
	g.once(t)
	d := g.state("drop-shop-cart").Diagnosis
	if d == nil || d.Target == nil || d.Target.Name != "frontend" || !strings.Contains(d.Conclusion.Cause, "入口是 frontend") {
		t.Fatalf("%+v", d)
	}
}

// Negative: two unrelated drops that merely coincide are diagnosed one by one (after the short gather wait); three
// drops in different namespaces, or spread beyond the window, form no group either.
func TestTrafficDropsNotGrouped(t *testing.T) {
	for _, c := range []struct {
		name string
		ss   []contract.Symptom
	}{
		{"two at once", drops("shop", "search", "reviews")},
		{"different namespaces", append(append(drops("shop", "cart"), drops("blog", "web")...), drops("mail", "smtp")...)},
		{"spread out", []contract.Symptom{sym("a", intake.KindTrafficDrop, "shop", "a", 0), sym("b", intake.KindTrafficDrop, "shop", "b", 6*time.Minute),
			sym("c", intake.KindTrafficDrop, "shop", "c", 12*time.Minute)}},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newCascadeRig(t, Options{ReportOnly: true, Cascade: hold})
			g.alert.set(c.ss...)
			g.once(t)
			if got := g.diag.diagnosed(); len(got) != 0 {
				t.Fatalf("diagnosed before the gather wait: %v", got)
			}
			g.clock.add(2 * time.Minute)
			g.once(t)
			if got := g.diag.diagnosed(); len(got) != len(c.ss) {
				t.Fatalf("diagnosed %v, want all %d on their own", got, len(c.ss))
			}
			for _, s := range c.ss {
				if inc := g.state(s.ID); inc.Symptom.Annotations[AnnotationTrafficGroup] != "" {
					t.Fatalf("%s grouped", s.ID)
				}
			}
		})
	}
}

type graphProm []prometheus.Sample

func (p graphProm) Vector(context.Context, string, time.Time) ([]prometheus.Sample, error) {
	return p, nil
}

func TestServiceGraphEntry(t *testing.T) {
	edge := func(c, s string) prometheus.Sample {
		return prometheus.Sample{Labels: map[string]string{"client": c, "server": s}, Value: 10}
	}
	e := &ServiceGraphEntry{Prom: graphProm{edge("frontend", "cart"), edge("cart", "db"), edge("frontend", "ad"), edge("loadgen", "frontend")}}
	if got, _ := e.Entry(context.Background(), "shop", []string{"cart", "db", "frontend", "ad"}, t0); got != "frontend" {
		t.Fatalf("entry %q", got)
	}
	// two members nobody (in the group) calls: unknown
	e = &ServiceGraphEntry{Prom: graphProm{edge("frontend", "cart"), edge("worker", "db")}}
	if got, _ := e.Entry(context.Background(), "shop", []string{"cart", "db", "frontend", "worker"}, t0); got != "" {
		t.Fatalf("ambiguous entry %q", got)
	}
}
