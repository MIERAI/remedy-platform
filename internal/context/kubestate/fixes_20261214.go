package kubestate

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Two facts of fixes_2026_12_14, each written only with its switch (Provider.StrayOverDrift / Provider.DriftMemory);
// off, the labels and the text are byte for byte as before.
//
// A stray object that drives a drift (StrayOverDrift). The drift check sees that an object differs from the
// repository; the undeclared-object check sees an object nobody declared. When that object runs something that names
// the drifted object as a Kubernetes object (a command / argument / literal env value such as `deployment/api`,
// `scale deployment api`, or an API path `/deployments/api/scale`), it existed before the drift was written and it is
// active (a CronJob not suspended, a Job, a workload with replicas), the drift is its doing and it will write it again:
// re-applying the repository's state is undone at its next run. LabelStrayDrives names such pairs; the resync of that
// object is then not proposed (axisrules.PlatformFix, the rule engine), a human removes the stray object first.
//
// A drift that was restored (DriftMemory). The drift check reads the cluster now. When a resync for one incident has
// just put an object back to the repository's state while the pods of another incident of the same fault are still
// crashing, that incident's snapshot shows no drift, and a model's out_of_band origin has no drift fact behind it. The
// provider remembers the recent drift findings it saw (per namespace, for the lookback); an object it saw drifting,
// that matches the repository now and was written again after the symptom started (the restoring write) is a restored
// drift: LabelDriftRestored. decide counts it as the drift finding an out_of_band origin needs; it never makes a
// resync (the object is already back). A drift restored before the symptom started (an earlier fault, a reset) does
// not count.
const (
	LabelStrayDrives          = "remedy_k8s_stray_drives"           // "<stray Kind/name>><drifted Kind/name>" pairs, "+"-joined
	LabelDriftRestored        = "remedy_k8s_drift_restored"         // restored drifts (count)
	LabelDriftRestoredObjects = "remedy_k8s_drift_restored_objects" // them, Kind/name "+"-joined ("none")
)

// strayClockSkew: how much later than the drift's last write the stray may have been created (clocks of the API
// server's writes are the same, the margin covers a create and a first run in the same second).
const strayClockSkew = time.Minute

// kindAliases: how a command names an object of the kinds the drift check compares (kubectl kinds, short names,
// resource paths).
var kindAliases = map[string][]string{
	"Deployment":  {"deployment", "deployments", "deploy", "deployment.apps", "deployments.apps"},
	"StatefulSet": {"statefulset", "statefulsets", "sts", "statefulset.apps", "statefulsets.apps"},
	"Service":     {"service", "services", "svc"},
}

// namesObject: text names kind/name as a Kubernetes object (`<kind>/<name>`, `<kind> <name>`, `/<resource>/<name>`),
// the name ending at a character that cannot be part of a name.
func namesObject(text, kind, name string) bool {
	al := kindAliases[kind]
	if len(al) == 0 || name == "" {
		return false
	}
	q := make([]string, len(al))
	for i, a := range al {
		q[i] = regexp.QuoteMeta(a)
	}
	re := regexp.MustCompile(`(^|[^a-z0-9.-])(` + strings.Join(q, "|") + `)(/|\s+)` + regexp.QuoteMeta(strings.ToLower(name)) + `($|[^a-z0-9.-])`)
	return re.MatchString(strings.ToLower(text))
}

// runText: everything the pods of a pod spec are told to do (commands, arguments, literal env values), for namesObject
// only (never written anywhere).
func runText(sp podSpec) string {
	var parts []string
	for _, c := range append(append([]container(nil), sp.InitContainers...), sp.Containers...) {
		parts = append(parts, c.Command...)
		parts = append(parts, c.Args...)
		for _, e := range c.Env {
			parts = append(parts, e.Value)
		}
	}
	return strings.Join(parts, " ")
}

// activeRunText: the run text of the live stray object kind/name, if it runs anything now ("" = not found, a Service,
// a suspended CronJob, a workload scaled to zero).
func (s *Snapshot) activeRunText(kind, name string) string {
	for _, b := range s.Batches {
		if b.Kind != kind || b.Metadata.Name != name {
			continue
		}
		if b.Kind == "CronJob" && b.Spec.Suspend != nil && *b.Spec.Suspend {
			return ""
		}
		return runText(b.podSpec())
	}
	for _, w := range s.Workloads {
		if w.Kind == kind && w.Metadata.Name == name && w.desired() > 0 {
			return runText(w.Spec.Template.Spec)
		}
	}
	return ""
}

// StrayDrives: the pairs (stray, recently drifted object) where the stray object is active, existed before the drift's
// last write, and names the drifted object in what it runs. Sorted.
func (s *Snapshot) StrayDrives(strays []StrayFinding, drift []DriftFinding) []string {
	var out []string
	for _, d := range drift {
		if !d.Recent {
			continue
		}
		for _, st := range strays {
			if st.Kind == d.Kind && st.Name == d.Name {
				continue
			}
			if !d.ChangedAt.IsZero() && st.CreatedAt.After(d.ChangedAt.Add(strayClockSkew)) {
				continue // made after the drift was written: not its author
			}
			if namesObject(s.activeRunText(st.Kind, st.Name), d.Kind, d.Name) {
				out = append(out, st.String()+">"+d.Kind+"/"+d.Name)
			}
		}
	}
	sort.Strings(out)
	return out
}

// strayDrivesLines: the k8s_state lines for the pairs.
func strayDrivesLines(pairs []string) []string {
	var out []string
	for _, p := range pairs {
		stray, drifted, _ := strings.Cut(p, ">")
		out = append(out, fmt.Sprintf("Stray drives drift: %s (not declared by the repository) names %s in what it runs and existed before "+
			"%s was changed: it is the likely author of the drift and will write it again — re-applying the repository's state is undone at "+
			"its next run; removing %s (a human action) comes first.", stray, drifted, drifted, stray))
	}
	return out
}

// driftSeen: a recent drift finding the provider saw.
type driftSeen struct {
	diffs  string
	seenAt time.Time
}

// driftMemory: per namespace, Kind/name → the last time a recent drift of it was seen.
type driftMemory struct {
	mu sync.Mutex
	m  map[string]map[string]driftSeen
}

// restored: the remembered drifts of ns seen after since, on objects that do not differ now (drifting: every current
// drift finding, recent or not) and were written after both the symptom start and the time the drift was seen. Then
// it remembers the recent drifts of this snapshot and forgets what is older than forget.
func (m *driftMemory) restored(ns string, s *Snapshot, drift []DriftFinding, startsAt, since, now, forget time.Time) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.m == nil {
		m.m = map[string]map[string]driftSeen{}
	}
	seen := m.m[ns]
	drifting := map[string]bool{}
	for _, d := range drift {
		drifting[d.Kind+"/"+d.Name] = true
	}
	var out []string
	for key, e := range seen {
		if drifting[key] || e.seenAt.Before(since) || startsAt.IsZero() {
			continue
		}
		kind, name, _ := strings.Cut(key, "/")
		at, ok := s.writtenAt(kind, name)
		if ok && at.After(startsAt) && !at.Before(e.seenAt.Add(-strayClockSkew)) {
			out = append(out, key)
		}
	}
	sort.Strings(out)
	if seen == nil {
		seen = map[string]driftSeen{}
		m.m[ns] = seen
	}
	for _, d := range drift {
		if d.Recent && !d.Missing {
			seen[d.Kind+"/"+d.Name] = driftSeen{diffs: strings.Join(d.Diffs, "; "), seenAt: now}
		}
	}
	for key, e := range seen {
		if e.seenAt.Before(forget) {
			delete(seen, key)
		}
	}
	return out
}

// diffsOf: what the remembered drift of ns key was.
func (m *driftMemory) diffsOf(ns, key string) (string, time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.m[ns][key]
	return e.diffs, e.seenAt
}

// writtenAt: the last write of a live workload / Service.
func (s *Snapshot) writtenAt(kind, name string) (time.Time, bool) {
	for _, w := range s.Workloads {
		if w.Kind == kind && w.Metadata.Name == name {
			return w.Metadata.changedAt(), true
		}
	}
	if kind == "Service" {
		for _, v := range s.Services {
			if v.Metadata.Name == name {
				return v.Metadata.changedAt(), true
			}
		}
	}
	return time.Time{}, false
}

// fixes20261214: the labels and text lines of the switches on (nil, nil with both off or without a drift check).
func (p *Provider) fixes20261214(ns string, s *Snapshot, f Facts, startsAt, now time.Time) (labels map[string]string, lines []string) {
	if !f.DriftChecked || (!p.StrayOverDrift && !p.DriftMemory) {
		return nil, nil
	}
	labels = map[string]string{}
	if p.StrayOverDrift {
		pairs := s.StrayDrives(f.Strays, f.Drift)
		if len(pairs) > 0 {
			labels[LabelStrayDrives] = strings.Join(pairs, "+")
			lines = append(lines, strayDrivesLines(pairs)...)
		}
	}
	if p.DriftMemory {
		lb := p.Lookback
		if lb <= 0 {
			lb = DefaultLookback
		}
		keys := p.memory.restored(ns, s, f.Drift, startsAt, f.Since, now, now.Add(-2*lb))
		labels[LabelDriftRestored], labels[LabelDriftRestoredObjects] = strconv.Itoa(len(keys)), orNoneJoin(keys)
		for _, k := range keys {
			diffs, at := p.memory.diffsOf(ns, k)
			lines = append(lines, fmt.Sprintf("Drift restored: %s differed from the gitops repository when the platform looked at %s (%s) and "+
				"matches it now: it was written again after the symptom started (a resync or a hand edit put it back). The out-of-band change "+
				"was there shortly before; pods started from it may still be failing.", k, at.UTC().Format(time.RFC3339), diffs))
		}
	}
	return labels, lines
}
