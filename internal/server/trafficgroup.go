package server

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/intake"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
)

// Traffic outage groups (design §6.18): when the entry is cut, every service behind it reports "traffic dropped / no
// requests" at once — one incident each, each diagnosed on its own as "its own network problem". The cascade hold does
// not help (no object-state root). Instead: at least TrafficGroupMin traffic-drop incidents of one namespace whose
// onsets lie within TrafficGroupWindow of each other form a group, diagnosed ONCE by the platform as an upstream /
// entry traffic interruption (no_traffic, L0, no model call); its target is the entry when the service graph names
// exactly one member no other member calls, else "entry unknown". The other members wait behind it (no timeout) and
// close with it; a traffic-drop incident of that namespace arriving later within the window joins the group.
// Fewer than TrafficGroupMin drops at once — two unrelated drops that merely coincide — are diagnosed one by one.

// AnnotationTrafficGroup: the group's leader incident (on the leader itself too); AnnotationTrafficGroupMembers: the
// members' targets (ns/name, "+"-joined), on the leader.
const (
	AnnotationTrafficGroup        = "remedy.traffic_group"
	AnnotationTrafficGroupMembers = "remedy.traffic_group_members"
	defaultTrafficGroupMin        = 3
	defaultTrafficGroupWindow     = 5 * time.Minute
	trafficGroupRule              = "traffic-outage-group"
	// trafficGroupGather: how long a lone traffic-drop incident from the alert scan waits for others before it is
	// diagnosed on its own
	trafficGroupGather = time.Minute
)

// TrafficEntryFinder: the entry (the member no other member calls) of a set of services, "" = unknown.
type TrafficEntryFinder interface {
	Entry(ctx context.Context, ns string, services []string, before time.Time) (string, error)
}

func trafficKind(inc port.Incident) bool { return inc.Symptom.Kind == intake.KindTrafficDrop }

func groupLeader(inc port.Incident) string { return inc.Symptom.Annotations[AnnotationTrafficGroup] }

func (s *Server) trafficGroupMin() int {
	if s.o.Cascade.TrafficGroupMin != 0 {
		return s.o.Cascade.TrafficGroupMin
	}
	return defaultTrafficGroupMin
}

func (s *Server) trafficGroupWindow() time.Duration {
	if s.o.Cascade.TrafficGroupWindow > 0 {
		return s.o.Cascade.TrafficGroupWindow
	}
	return defaultTrafficGroupWindow
}

// groupTraffic: forms traffic outage groups among the not yet diagnosed incidents of todo (annotating and storing
// them) and adds new leaders to the view's holders. Returns the incidents that wait for more of their kind (a drop the
// alert scan saw less than trafficGroupGather ago that may still become part of a group).
func (s *Server) groupTraffic(ctx context.Context, r *Report, v *cascadeView, todo []port.Incident, now time.Time) map[string]bool {
	wait := map[string]bool{}
	min, win := s.trafficGroupMin(), s.trafficGroupWindow()
	if min < 2 {
		return wait // grouping off (cascade.traffic_group_min: -1)
	}
	byNS := map[string][]int{}
	for i, inc := range todo {
		if !trafficKind(inc) || groupLeader(inc) != "" || inc.State != StateOpen || len(inc.PreviousFixes) > 0 || len(inc.Tried) > 0 ||
			inc.Symptom.Target.Namespace == "" {
			continue
		}
		// an open group of this namespace and window: join it
		if l := v.trafficLeader(inc, win); l != "" {
			todo[i].Symptom.Annotations = withAnnotation(inc.Symptom.Annotations, AnnotationTrafficGroup, l)
			todo[i].UpdatedAt = now
			s.put(ctx, r, todo[i])
			continue
		}
		byNS[inc.Symptom.Target.Namespace] = append(byNS[inc.Symptom.Target.Namespace], i)
	}
	for _, idx := range byNS {
		sort.SliceStable(idx, func(a, b int) bool { return todo[idx[a]].Symptom.StartsAt.Before(todo[idx[b]].Symptom.StartsAt) })
		for a := 0; a < len(idx); {
			b := a
			for b+1 < len(idx) && todo[idx[b+1]].Symptom.StartsAt.Sub(todo[idx[a]].Symptom.StartsAt) <= win {
				b++
			}
			if b-a+1 < min {
				// not (yet) a group: a drop just seen by the alert scan waits a moment for the others of an outage (their
				// alerts fire within a scan or two of each other); handed-in symptoms (replay, manual) never wait
				for _, i := range idx[a : b+1] {
					inc := todo[i]
					if fromCompleteScanner(inc.Symptom) && inc.Symptom.Annotations[contract.AnnotationEvalPinned] == "" &&
						now.Sub(inc.CreatedAt) < trafficGroupGather {
						wait[inc.ID] = true
					}
				}
				a = b + 1
				continue
			}
			leader := &todo[idx[a]]
			var members []string
			for _, i := range idx[a : b+1] {
				t := todo[i].Symptom.Target
				members = append(members, t.Namespace+"/"+t.Name)
				todo[i].Symptom.Annotations = withAnnotation(todo[i].Symptom.Annotations, AnnotationTrafficGroup, leader.ID)
				todo[i].UpdatedAt = now
			}
			leader.Symptom.Annotations = withAnnotation(leader.Symptom.Annotations, AnnotationTrafficGroupMembers, strings.Join(members, "+"))
			for _, i := range idx[a : b+1] {
				s.put(ctx, r, todo[i])
			}
			v.holders = append(v.holders, *leader)
			a = b + 1
		}
	}
	return wait
}

// trafficLeader: the open group leader a traffic-drop incident joins ("" = none).
func (v cascadeView) trafficLeader(inc port.Incident, win time.Duration) string {
	for _, h := range v.holders {
		if groupLeader(h) != h.ID || h.Symptom.Target.Namespace != inc.Symptom.Target.Namespace {
			continue
		}
		if d := inc.Symptom.StartsAt.Sub(h.Symptom.StartsAt); d >= -win && d <= win {
			return h.ID
		}
	}
	return ""
}

// trafficGroupDiagnosis: the platform's diagnosis of a group leader — no model call.
func (s *Server) trafficGroupDiagnosis(ctx context.Context, r *Report, sy contract.Symptom) contract.Diagnosis {
	members := strings.Split(sy.Annotations[AnnotationTrafficGroupMembers], "+")
	ns := sy.Target.Namespace
	var names []string
	for _, m := range members {
		names = append(names, strings.TrimPrefix(m, ns+"/"))
	}
	d := contract.Diagnosis{Schema: contract.SchemaDiagnosis, Symptom: sy.ID, By: "rule", Rule: trafficGroupRule}
	entry := ""
	if s.d.TrafficEntry != nil {
		e, err := s.d.TrafficEntry.Entry(ctx, ns, names, sy.StartsAt)
		if err != nil {
			r.fail(fmt.Errorf("traffic group entry %s: %w", sy.ID, err)) // entry unknown
		}
		entry = e
	}
	cause := i18n.T("srv.tgroup.cause-unknown", len(members), ns, strings.Join(names, ", "))
	if entry != "" {
		cause = i18n.T("srv.tgroup.cause-entry", len(members), ns, strings.Join(names, ", "), entry)
		t := sy.Target
		t.Name, t.Labels = entry, nil
		d.Target = &t
	}
	d.Conclusion = &contract.Conclusion{Category: "no_traffic", Layer: contract.L0NoFix, Cause: cause, Confidence: 1}
	d.Reason = i18n.T("srv.tgroup.reason")
	return d
}

// ServiceGraphEntry: the entry from the OTel service graph (traces_service_graph_request_total{client, server}, the
// collector's servicegraph connector) in the half hour before the outage: the one member that calls another member and
// is called by none. Several or none → unknown.
type ServiceGraphEntry struct {
	Prom interface {
		Vector(ctx context.Context, expr string, at time.Time) ([]prometheus.Sample, error)
	}
}

func (e *ServiceGraphEntry) Entry(ctx context.Context, _ string, services []string, before time.Time) (string, error) {
	if e == nil || e.Prom == nil || len(services) == 0 {
		return "", nil
	}
	in := map[string]bool{}
	for _, s := range services {
		in[s] = true
	}
	ss, err := e.Prom.Vector(ctx, `sum by (client, server) (increase(traces_service_graph_request_total[30m])) > 0`, before)
	if err != nil {
		return "", err
	}
	calls, called := map[string]bool{}, map[string]bool{}
	for _, x := range ss {
		c, sv := x.Labels["client"], x.Labels["server"]
		if in[c] && in[sv] && c != sv {
			calls[c], called[sv] = true, true
		}
	}
	var roots []string
	for _, s := range services {
		if calls[s] && !called[s] {
			roots = append(roots, s)
		}
	}
	if len(roots) != 1 {
		return "", nil
	}
	return roots[0], nil
}
