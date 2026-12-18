// Package recentchange: a port.ContextProvider that tells the diagnoser and the rule engine whether
// the symptom's target workload changed shortly before the symptom started (design §6.7: deploy-
// induced faults are the largest share of real incidents, and the first mitigation for them is a
// rollback).
//
// It asks Prometheus (read-only instant queries, evaluated at the symptom's start; the ReplicaSet queries
// also a little after it, see rolloutSamples) about the target's pods through kube-state-metrics:
//
//	current  min by (container, image) (kube_pod_container_info{…} * on(namespace, pod) group_left() kube_pod_start_time{…})
//	         → the images running at the symptom start, each with the start time of its oldest pod
//	window   count by (container, image) (max_over_time(kube_pod_container_info{…}[lookback]))
//	         → every image seen in the lookback window before the symptom
//
// The newest running image whose pods started within the lookback, with exactly one other image seen
// in the window, is an image change from that other image (the previous version) to the newest one; its
// time is when the first new pod started. Pods selected: <name>-<hash>-<hash> (Deployment / Argo
// Rollouts ReplicaSets) and <name>-<ordinal> (StatefulSet), which keeps `api` from matching
// `api-worker`. A rollback to an image that is still in use, several earlier images in the window, or
// a change older than the lookback leave the previous version unknown: the facts are reported, a
// rollback is then not proposed.
//
// Results go into target labels (contract.LabelChange* — rules read them as $label_…, the platform's
// rollback check reads them) and into the annotation contract.AnnotationRecentChange as text for the AI.
package recentchange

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

// DefaultLookback: how far before the symptom start a change is looked for.
const DefaultLookback = 2 * time.Hour

// Vectorer: instant vector queries with labels (prometheus.Source).
type Vectorer interface {
	Vector(ctx context.Context, expr string, at time.Time) ([]prometheus.Sample, error)
}

// Provider: see the package doc.
type Provider struct {
	Src      Vectorer
	Lookback time.Duration
	// MinHealthy: with several earlier images in the window, the previous version is the newest image that
	// was healthy (≥ 1 ready container) for at least this long; default DefaultMinHealthy.
	MinHealthy time.Duration
	// SyncWindow: how long after a repository commit the rollout it causes may start (the gitops controller's sync
	// delay); default DefaultSyncWindow. A rollout of the commit's change that starts later is not taken as its
	// rollout.
	SyncWindow time.Duration
	// ConfigRefs (on with action_policy.revert_only_cause): when the repository finding is "1", also check the
	// ConfigMaps / Secrets the workload references (workloadspec.LabelConfigRefs) for writes after the commit
	// (configrefs.go) and write LabelConfigRefsChanged, for revert_only_cause's "only a condition" case. Only the label:
	// the text and the origin are unchanged. Off = no query, no label.
	ConfigRefs bool
	// TemplateRollout (the origin part, rollout.go): a rollout is also seen from the workload's pod template
	// (a ReplicaSet / StatefulSet revision created in the lookback) when no container of the new template started —
	// pods that stay Pending, gated or are never created. Off = as before.
	TemplateRollout bool
	// Settle: how long after the symptom start the ReplicaSet / revision queries look as well (default DefaultSettle,
	// capped at Now). See rolloutSamples.
	Settle time.Duration
	// Now: the clock for the Settle cap (default time.Now).
	Now func() time.Time
	// RevivedReplicaSets (recent_change.revived_replicasets, revived.go): a ReplicaSet scaled up again (a rollout to a
	// pod template the workload ran before) is also a rollout. Off = no query, as before.
	RevivedReplicaSets bool
}

// DefaultSettle: covers a scrape interval of kube-state-metrics (15–30 s usually) plus the rule evaluation after it.
const DefaultSettle = time.Minute

// DefaultSyncWindow: how long after a commit the first ReplicaSet of its change may be created.
const DefaultSyncWindow = 5 * time.Minute

// DefaultMinHealthy: how long an earlier image must have run ready to count as a healthy revision.
const DefaultMinHealthy = 10 * time.Minute

// New returns a provider over src.
func New(src Vectorer, lookback time.Duration) *Provider {
	return &Provider{Src: src, Lookback: lookback}
}

var dnsRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$`)

// Change: what the provider found for one target.
type Change struct {
	Kind      string // image | restart | none
	Container string
	From, To  string    // images (image change)
	At        time.Time // first new pod started
	Lead      time.Duration
	Others    []string // other earlier images when the previous one is ambiguous
	Note      string
	// RolloutLeads: symptom start − creation time of each ReplicaSet of the target created within the lookback
	// (kube_replicaset_created; the pod template changed: an image, env, resources, a probe … — not a scale or a
	// restart of a pod). Newest first (smallest lead first). RolloutsSeen: the ReplicaSet series exist at all
	// (kube-state-metrics exports them, the target is a Deployment / Rollout): without them the pods' start times
	// stand in for the rollout.
	RolloutLeads []time.Duration
	RolloutsSeen bool
}

func (p *Provider) lookback() time.Duration {
	if p.Lookback > 0 {
		return p.Lookback
	}
	return DefaultLookback
}

// Selector: the label matchers of the target's pods.
func Selector(namespace, name string) string {
	q := regexp.QuoteMeta(name)
	return fmt.Sprintf(`namespace=%q,pod=~%q`, namespace, q+"-([a-z0-9]+-[a-z0-9]+|[0-9]+)")
}

// Queries: the two queries for a target (exported for tests and docs).
func Queries(namespace, name string, lookback time.Duration) (current, window string) {
	sel := Selector(namespace, name)
	current = fmt.Sprintf(`min by (container, image) (kube_pod_container_info{%s} * on(namespace, pod) group_left() kube_pod_start_time{%s})`, sel, sel)
	window = fmt.Sprintf(`count by (container, image) (max_over_time(kube_pod_container_info{%s}[%s]))`, sel, promDuration(lookback))
	return current, window
}

// RolloutQuery: the creation times of the ReplicaSets that belong to the target (a Deployment or an Argo
// Rollout) — one series per ReplicaSet; a ReplicaSet exists once per pod template, so a creation time is the moment
// the template changed (a scale does not create one; a pod restarting does not).
func RolloutQuery(namespace, name string) string {
	return fmt.Sprintf(`max by (replicaset) (kube_replicaset_created{namespace=%q,replicaset=~%q} * on(namespace, replicaset) kube_replicaset_owner{namespace=%q,owner_kind=~"Deployment|Rollout",owner_name=%q})`,
		namespace, regexp.QuoteMeta(name)+"-[a-z0-9]+", namespace, name)
}

func promDuration(d time.Duration) string {
	if d%time.Hour == 0 {
		return strconv.Itoa(int(d/time.Hour)) + "h"
	}
	return strconv.Itoa(int(math.Ceil(d.Minutes()))) + "m"
}

// Enrich implements port.ContextProvider. Targets without namespace / workload name are left alone.
func (p *Provider) Enrich(ctx context.Context, s *contract.Symptom) error {
	ns, name := s.Target.Namespace, s.Target.Name
	if ns == "" || name == "" || !dnsRe.MatchString(ns) || !dnsRe.MatchString(name) || s.StartsAt.IsZero() {
		return nil
	}
	lb := p.LookbackFor(s.Target.Labels)
	c, err := p.find(ctx, ns, name, s.StartsAt, lb)
	if err != nil {
		return fmt.Errorf("recent change: %w", err)
	}
	labels := make(map[string]string, len(s.Target.Labels)+8)
	for k, v := range s.Target.Labels {
		labels[k] = v
	}
	labels[contract.LabelChange] = c.Kind
	labels[contract.LabelChangeImage] = "0"
	labels[contract.LabelChangeLead] = ""
	labels[contract.LabelChangeContainer] = c.Container
	labels[contract.LabelChangeImageFrom], labels[contract.LabelChangeImageTo] = c.From, c.To
	labels[contract.LabelChangeTagFrom], labels[contract.LabelChangeTagTo] = Tag(c.From), Tag(c.To)
	if c.Kind != "none" {
		labels[contract.LabelChangeLead] = strconv.FormatInt(int64(c.Lead/time.Second), 10)
	}
	if c.Kind == "image" {
		labels[contract.LabelChangeImage] = "1"
	}
	text := c.Text(ns, name, s.StartsAt, lb)
	if lb != p.lookback() {
		text += BaselineLine(lb)
	}
	if g, line := GitopsFact(labels, c, lb, p.syncWindow()); g != "" {
		labels[contract.LabelChangeGitops] = g
		text += line
		if p.ConfigRefs && g == "1" {
			labels[LabelConfigRefsChanged], _ = p.configRefsFact(ctx, ns, labels, s.StartsAt)
		}
	}
	s.Target.Labels = labels
	ann := make(map[string]string, len(s.Annotations)+1)
	for k, v := range s.Annotations {
		ann[k] = v
	}
	ann[contract.AnnotationRecentChange] = text
	s.Annotations = ann
	return nil
}

// clockSkew: how much earlier than the commit time a rollout may appear (git and kubelet clocks differ).
const clockSkew = time.Minute

// GitopsFact: whether the fault came in through the repository, from the repository commit labels (workloadspec,
// contract.LabelRepoCommit*) and the rollout found here: "1" when a commit changed the target within the lookback
// before the symptom and the rollout of that change followed it — the target's first new ReplicaSet within
// syncWindow of the commit, and no other ReplicaSet after it (the pod template did not change again by another
// hand) — still before the symptom; "0" when the repository was looked at and that does not hold; "" when it was
// not looked at. Without ReplicaSet series the pods' start time stands in for the rollout. line: the finding for the
// AI (and reports).
func GitopsFact(labels map[string]string, c Change, lookback, syncWindow time.Duration) (fact, line string) {
	commit, ok := labels[contract.LabelRepoCommit]
	if !ok || commit == "" {
		return "", ""
	}
	if commit == "none" {
		return "0", "  repository: no commit in the gitops repository changed this workload's rendered manifest before the symptom (recent history).\n"
	}
	lead, err := strconv.ParseInt(labels[contract.LabelRepoCommitLead], 10, 64)
	if err != nil {
		return "", ""
	}
	cl := time.Duration(lead) * time.Second
	var b strings.Builder
	fmt.Fprintf(&b, "  repository: commit %s %q changed this workload's rendered manifest %s before the symptom (files: %s).",
		commit, labels[contract.LabelRepoCommitSubject], cl.Round(time.Second), labels[contract.LabelRepoCommitFiles])
	if paths := labels[contract.LabelRepoCommitPaths]; paths != "" {
		fmt.Fprintf(&b, " Fields it changed: %s.", paths)
	}
	if cl < 0 || cl > lookback {
		b.WriteString(" It is outside the lookback: not taken as the change behind the symptom.\n")
		return "0", b.String()
	}
	var delay time.Duration // commit → the rollout of its change
	var after int           // rollouts since the commit
	if c.RolloutsSeen {
		// A ReplicaSet created after the commit (lead <= cl) is a rollout of it. One created up to clockSkew before the
		// commit time counts only when none exists after it (the clocks differ, the rollout is that one); otherwise it
		// is an earlier change of the template (the previous sync) and is not this commit's rollout, nor a second
		// change after it.
		first, skewed := time.Duration(-1), time.Duration(-1)
		var nSkewed int
		for _, l := range c.RolloutLeads {
			switch {
			case l < 0:
			case l <= cl:
				after++
				if l > first {
					first = l
				}
			case l <= cl+clockSkew:
				nSkewed++
				if l > skewed {
					skewed = l
				}
			}
		}
		if after == 0 && nSkewed > 0 {
			after, first = nSkewed, skewed
		}
		if after > 0 {
			delay = cl - first
		}
	} else if (c.Kind == "image" || c.Kind == "restart") && c.Lead >= 0 && c.Lead <= cl+clockSkew {
		after, delay = 1, cl-c.Lead
	}
	switch {
	case after == 0:
		b.WriteString(" No rollout of the workload followed it before the symptom: not taken as the change behind the symptom.\n")
		return "0", b.String()
	case delay > syncWindow:
		fmt.Fprintf(&b, " The first rollout after it started %s later, outside the sync window (%s): not taken as the rollout of that commit.\n",
			delay.Round(time.Second), syncWindow)
		return "0", b.String()
	case after > 1:
		fmt.Fprintf(&b, " The pod template changed %d times after it (the first %s after the commit): what runs now is not only that commit's change, so the platform does not take the origin as gitops_change.\n", after, delay.Round(time.Second))
		return "0", b.String()
	}
	b.WriteString(" The pods were replaced after it (the rollout above): the platform takes the origin as gitops_change.\n")
	return "1", b.String()
}

func (p *Provider) syncWindow() time.Duration {
	if p.SyncWindow > 0 {
		return p.SyncWindow
	}
	return DefaultSyncWindow
}

type running struct {
	image string
	start float64
}

// Find runs the queries for one target at the symptom start.
func (p *Provider) Find(ctx context.Context, ns, name string, at time.Time) (Change, error) {
	return p.find(ctx, ns, name, at, p.lookback())
}

// LookbackFor: the lookback for a symptom whose target carries labels: the configured one, cut at the newest baseline
// commit when the workload spec context found one (recent_change.baseline_markers: nothing before it is a recent
// change, rollout.go). Every recent-change finding of the symptom — the target's own, its upstream workloads', the
// dependency localization's suspect — uses it, so they all agree on where "recent" starts.
func (p *Provider) LookbackFor(labels map[string]string) time.Duration {
	lb := p.lookback()
	if b, ok := baselineLead(labels); ok && b < lb {
		lb = b
	}
	return lb
}

// FindWithin: Find over the lookback lb (LookbackFor).
func (p *Provider) FindWithin(ctx context.Context, ns, name string, at time.Time, lb time.Duration) (Change, error) {
	return p.find(ctx, ns, name, at, lb)
}

// find: Find over the lookback lb.
func (p *Provider) find(ctx context.Context, ns, name string, at time.Time, lb time.Duration) (Change, error) {
	qc, qw := Queries(ns, name, lb)
	cur, err := p.Src.Vector(ctx, qc, at)
	if err != nil {
		return Change{}, err
	}
	win, err := p.Src.Vector(ctx, qw, at)
	if err != nil {
		return Change{}, err
	}
	now := map[string][]running{}
	seen := map[string]map[string]bool{}
	for _, s := range cur {
		c, img := s.Labels["container"], Normalize(s.Labels["image"])
		if c == "" || img == "" || math.IsNaN(s.Value) {
			continue
		}
		now[c] = append(now[c], running{img, s.Value})
	}
	for _, s := range win {
		c, img := s.Labels["container"], Normalize(s.Labels["image"])
		if c == "" || img == "" {
			continue
		}
		if seen[c] == nil {
			seen[c] = map[string]bool{}
		}
		seen[c][img] = true
	}
	if len(now) == 0 {
		none := Change{Kind: "none", Note: "没有查到这个 workload 的 pod(kube_pod_container_info 没有数据)"}
		if !p.TemplateRollout {
			return none, nil
		}
		return p.templateRollout(ctx, ns, name, at, lb, none)
	}
	since := float64(at.Add(-lb).Unix())
	var best *Change
	containers := make([]string, 0, len(now))
	for c := range now {
		containers = append(containers, c)
	}
	sort.Strings(containers)
	for _, c := range containers {
		rs := now[c]
		sort.Slice(rs, func(i, j int) bool { return rs[i].start > rs[j].start })
		newest := rs[0]
		if newest.start < since {
			continue // nothing started within the window
		}
		prev := map[string]bool{}
		for img := range seen[c] {
			prev[img] = true
		}
		for _, r := range rs {
			prev[r.image] = true
		}
		delete(prev, newest.image)
		t := time.Unix(int64(newest.start), 0).UTC()
		ch := Change{Kind: "restart", Container: c, To: newest.image, At: t, Lead: at.Sub(t)}
		switch len(prev) {
		case 0:
		case 1:
			// the one earlier image is the previous version only if it ran healthy for a while: rolling back to
			// a version that never worked (zoo 2026-12-02: api had run does-not-exist before a reset; a later
			// restart looked like "does-not-exist → good", and the rollback went to does-not-exist) is no mitigation
			ch.Kind = "image"
			var only string
			for img := range prev {
				only = img
			}
			h, err := p.healthy(ctx, ns, name, c, at, []string{only})
			if err != nil {
				return Change{}, err
			}
			if h.image != "" {
				ch.From = only
			} else {
				ch.Others = []string{only}
				ch.Note = fmt.Sprintf("窗口里的上一个镜像 %s 没有持续健康 %s 以上(从没正常跑过), 不能当回滚目标", only, p.minHealthy())
			}
		default:
			ch.Kind = "image"
			for img := range prev {
				ch.Others = append(ch.Others, img)
			}
			sort.Strings(ch.Others)
			h, err := p.healthy(ctx, ns, name, c, at, ch.Others)
			if err != nil {
				return Change{}, err
			}
			if h.image != "" {
				ch.From = h.image
				ch.Note = fmt.Sprintf("窗口内有多个更早的镜像(%s): 上一个版本取最后一个持续健康的 %s(就绪 %d 分钟, 最后就绪 %s)",
					strings.Join(ch.Others, ", "), h.image, h.minutes, h.last.UTC().Format(time.RFC3339))
				ch.Others = nil
			} else {
				ch.Note = fmt.Sprintf("窗口内有多个更早的镜像, 没有一个持续健康 %s 以上, 判断不了上一个版本", p.minHealthy())
			}
		}
		// prefer image changes, then the most recent one
		if best == nil || (ch.Kind == "image" && best.Kind != "image") || (ch.Kind == best.Kind && ch.At.After(best.At)) {
			cp := ch
			best = &cp
		}
	}
	if best == nil {
		best = &Change{Kind: "none"}
	}
	if p.TemplateRollout {
		return p.templateRollout(ctx, ns, name, at, lb, *best)
	}
	rs, err := p.rolloutSamples(ctx, RolloutQuery(ns, name), "replicaset", at)
	if err != nil {
		return Change{}, err
	}
	best.RolloutLeads, best.RolloutsSeen = rolloutLeads(rs, at, lb)
	return p.withRevived(ctx, ns, name, at, lb, *best)
}

// rolloutSamples: the samples of a ReplicaSet / revision query (one series per key label) at the symptom start, plus
// the series that appear only within Settle after it (capped at Now).
//
// The symptom start is an alert's activeAt, cut to the second, and the alert rule may run within the same second as,
// and right after, the scrape that brought the first sample of a new ReplicaSet (zoo 2026-12-16: scrape at :08.414,
// rule evaluation at :08.78, symptom start :08): an instant query at the start does not yet see that ReplicaSet,
// although it was created seconds before. A series that only the later query returns carries its own time (the
// creation time / the first time seen), and the callers drop every one after the symptom start, so a rollout after
// the symptom is still not taken; the series of the query at the start are kept as they are (one that goes stale
// within Settle is not lost).
func (p *Provider) rolloutSamples(ctx context.Context, expr, key string, at time.Time) ([]prometheus.Sample, error) {
	out, err := p.Src.Vector(ctx, expr, at)
	if err != nil {
		return nil, err
	}
	settle := p.Settle
	if settle <= 0 {
		settle = DefaultSettle
	}
	now := time.Now
	if p.Now != nil {
		now = p.Now
	}
	later := at.Add(settle)
	if n := now(); n.Before(later) {
		later = n
	}
	if !later.After(at) {
		return out, nil
	}
	more, err := p.Src.Vector(ctx, expr, later)
	if err != nil {
		return nil, err
	}
	have := make(map[string]bool, len(out))
	for _, s := range out {
		have[s.Labels[key]] = true
	}
	for _, s := range more {
		if k := s.Labels[key]; k != "" && !have[k] {
			have[k] = true
			out = append(out, s)
		}
	}
	return out, nil
}

// Normalize: one spelling per image — kube-state-metrics reports the same image as "remedy-zoo/web:1" for one
// pod and "docker.io/remedy-zoo/web:1" for another (seen 2026-12-01 in the zoo: a restart looked like an image
// change from a version to itself). The Docker Hub registry and library/ prefixes are dropped.
func Normalize(image string) string {
	for _, p := range []string{"docker.io/", "index.docker.io/", "registry-1.docker.io/"} {
		if strings.HasPrefix(image, p) {
			image = strings.TrimPrefix(image, p)
			image = strings.TrimPrefix(image, "library/")
			break
		}
	}
	return image
}

// Tag: the tag of an image reference (repo:tag → tag; repo@sha256:… → sha256:…; no tag → "").
func Tag(image string) string {
	if i := strings.LastIndex(image, "@"); i >= 0 {
		return image[i+1:]
	}
	slash := strings.LastIndex(image, "/")
	if i := strings.LastIndex(image, ":"); i > slash {
		return image[i+1:]
	}
	return ""
}

// Text: the finding in plain words for the AI diagnoser (and reports).
func (c Change) Text(ns, name string, startsAt time.Time, lookback time.Duration) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Recent change of %s/%s (platform record from kube-state-metrics, evaluated at the symptom start %s; lookback %s):\n",
		ns, name, startsAt.UTC().Format(time.RFC3339), lookback)
	switch c.Kind {
	case "image":
		if c.From != "" {
			fmt.Fprintf(&b, "  container %s: image changed %s -> %s; the first new pod started %s, %s before the symptom started.\n",
				c.Container, c.From, c.To, c.At.Format(time.RFC3339), c.Lead.Round(time.Second))
		} else {
			fmt.Fprintf(&b, "  container %s: now runs %s (first pod started %s, %s before the symptom); earlier images in the window: %s — no healthy previous version (%s).\n",
				c.Container, c.To, c.At.Format(time.RFC3339), c.Lead.Round(time.Second), strings.Join(c.Others, ", "), c.Note)
		}
		if c.From != "" && c.Note != "" {
			b.WriteString("  (" + c.Note + ")\n")
		}
		if c.Lead < 0 {
			b.WriteString("  The change happened AFTER the symptom started: it cannot have caused it.\n")
		}
	case "rollout": // the origin part only (rollout.go)
		fmt.Fprintf(&b, "  the pod template changed at %s (%s before the symptom: a new ReplicaSet / StatefulSet revision), but no container of the workload started since: "+
			"the new pods are Pending, gated, not created or not starting.\n", c.At.Format(time.RFC3339), c.Lead.Round(time.Second))
	case "restart":
		fmt.Fprintf(&b, "  container %s: pods (re)started at %s (%s before the symptom) with the same image %s — a restart or a non-image change (config, env, resources), not a new version.\n",
			c.Container, c.At.Format(time.RFC3339), c.Lead.Round(time.Second), c.To)
	default:
		fmt.Fprintf(&b, "  no new pods and no image change in the %s before the symptom.", lookback)
		if c.Note != "" {
			b.WriteString(" (" + c.Note + ")")
		}
		b.WriteString("\n")
	}
	return b.String()
}

func (p *Provider) minHealthy() time.Duration {
	if p.MinHealthy > 0 {
		return p.MinHealthy
	}
	return DefaultMinHealthy
}

type healthyImage struct {
	image   string
	minutes int
	last    time.Time
}

// HealthQueries: per image of a container, the minutes in the lookback with at least one ready container, and
// the last time it had one (kube-state-metrics; 1-minute resolution).
func HealthQueries(namespace, name, container string, lookback time.Duration) (minutes, last string) {
	sel := Selector(namespace, name)
	ready := fmt.Sprintf(`(sum by (image) (kube_pod_container_status_ready{%s,container=%q} * on(namespace, pod, container) group_left(image) kube_pod_container_info{%s,container=%q}) > 0)`,
		sel, container, sel, container)
	d := promDuration(lookback)
	return fmt.Sprintf(`count_over_time(%s[%s:1m])`, ready, d), fmt.Sprintf(`max_over_time(timestamp(%s)[%s:1m])`, ready, d)
}

// healthy: among candidates, the image that was ready for at least MinHealthy and was ready most recently
// (the last healthy revision); none → zero value.
func (p *Provider) healthy(ctx context.Context, ns, name, container string, at time.Time, candidates []string) (healthyImage, error) {
	qm, ql := HealthQueries(ns, name, container, p.lookback())
	mins, err := p.Src.Vector(ctx, qm, at)
	if err != nil {
		return healthyImage{}, err
	}
	lasts, err := p.Src.Vector(ctx, ql, at)
	if err != nil {
		return healthyImage{}, err
	}
	want := map[string]bool{}
	for _, c := range candidates {
		want[c] = true
	}
	byImage := map[string]*healthyImage{}
	for _, s := range mins {
		img := Normalize(s.Labels["image"])
		if want[img] && !math.IsNaN(s.Value) {
			byImage[img] = &healthyImage{image: img, minutes: int(s.Value)}
		}
	}
	for _, s := range lasts {
		if h := byImage[Normalize(s.Labels["image"])]; h != nil && !math.IsNaN(s.Value) {
			h.last = time.Unix(int64(s.Value), 0)
		}
	}
	var best healthyImage
	for _, h := range byImage {
		if time.Duration(h.minutes)*time.Minute < p.minHealthy() || h.last.IsZero() {
			continue
		}
		if best.image == "" || h.last.After(best.last) || (h.last.Equal(best.last) && h.image < best.image) {
			best = *h
		}
	}
	return best, nil
}

// rolloutLeads: the ReplicaSet creation times (samples of RolloutQuery) within the lookback before at, as leads
// (smallest first); seen: there was at least one ReplicaSet series.
func rolloutLeads(samples []prometheus.Sample, at time.Time, lookback time.Duration) (leads []time.Duration, seen bool) {
	for _, s := range samples {
		if s.Labels["replicaset"] == "" || math.IsNaN(s.Value) || s.Value <= 0 {
			continue
		}
		seen = true
		l := at.Sub(time.Unix(int64(s.Value), 0))
		if l >= 0 && l <= lookback {
			leads = append(leads, l)
		}
	}
	sort.Slice(leads, func(i, j int) bool { return leads[i] < leads[j] })
	return leads, seen
}
