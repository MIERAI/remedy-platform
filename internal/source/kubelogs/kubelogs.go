// Package kubelogs: container logs as evidence (design §6.17) — read-only `kubectl logs`, the last lines of a
// workload's containers (the previous container too when it restarted), secrets-like strings redacted before
// anything leaves this package.
//
// Logs are untrusted text: an application can write anything into them, including text that looks like an
// instruction or like the "right" diagnosis. So:
//
//   - a hypothesis never rests on log claims alone (the AI diagnoser's re-check: every expression of this source starts
//     with "logs:", and a hypothesis whose holding claims are all logs: claims is not accepted);
//   - rules read only counts of fixed, generic patterns (LabelAuthFailures) and always together with a metric or
//     state fact, and only for manual (report-only) causes;
//   - the text the model sees is redacted here and sanitized (instruction-like lines removed) by the diagnoser.
//
// Two parts: Source (port.Source "logs", for the AI's queries and claims: logs:<namespace>/<workload>:grep:<regex>)
// and Provider (port.ContextProvider: the target's recent log lines as the document "logs", only when a container of
// the target restarted, waits or logged errors; and the label LabelAuthFailures).
package kubelogs

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MIERAI/remedy-platform/internal/regress"
)

// Defaults.
const (
	DefaultTail    = 50 // lines per container (and per previous container)
	DefaultTimeout = 20 * time.Second
	MaxPods        = 3 // pods per workload read (the most troubled first)
	maxLine        = 300
)

// Fetcher: read-only access to pods and their logs (Kubectl in production, a fake in tests).
type Fetcher interface {
	Pods(ctx context.Context, namespace string) ([]byte, error)
	Logs(ctx context.Context, namespace, pod, container string, previous bool, tail int) ([]byte, error)
}

// Kubectl: `kubectl get pods -o json` and `kubectl logs --tail=N [--previous]` with an explicit kubeconfig (a
// read-only identity: get / list pods, get pods/log). Never the user's default config.
type Kubectl struct {
	Bin        string
	Kubeconfig string
	Context    string
	Timeout    time.Duration
}

var (
	dnsRe  = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$`)
	nameRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
)

func (k Kubectl) run(ctx context.Context, args ...string) ([]byte, error) {
	if k.Kubeconfig == "" {
		return nil, fmt.Errorf("kubelogs: kubeconfig is required")
	}
	to := k.Timeout
	if to <= 0 {
		to = DefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, to+5*time.Second)
	defer cancel()
	bin := k.Bin
	if bin == "" {
		bin = "kubectl"
	}
	full := []string{"--kubeconfig", k.Kubeconfig}
	if k.Context != "" {
		full = append(full, "--context", k.Context)
	}
	full = append(full, "--request-timeout", to.String())
	cmd := exec.CommandContext(ctx, bin, append(full, args...)...)
	var errb strings.Builder
	cmd.Stderr = &errb
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(errb.String())
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return nil, fmt.Errorf("kubectl %s: %v: %s", args[0], err, msg)
	}
	return out, nil
}

// Pods implements Fetcher.
func (k Kubectl) Pods(ctx context.Context, namespace string) ([]byte, error) {
	if !dnsRe.MatchString(namespace) {
		return nil, fmt.Errorf("kubelogs: bad namespace %q", namespace)
	}
	return k.run(ctx, "get", "pods", "-n", namespace, "-o", "json")
}

// Logs implements Fetcher.
func (k Kubectl) Logs(ctx context.Context, namespace, pod, container string, previous bool, tail int) ([]byte, error) {
	if !dnsRe.MatchString(namespace) || !dnsRe.MatchString(pod) || !nameRe.MatchString(container) {
		return nil, fmt.Errorf("kubelogs: bad name")
	}
	args := []string{"logs", "-n", namespace, pod, "-c", container, fmt.Sprintf("--tail=%d", tail)}
	if previous {
		args = append(args, "--previous")
	}
	return k.run(ctx, args...)
}

// pod: the fields read from `kubectl get pods -o json`.
type pod struct {
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Status struct {
		ContainerStatuses []struct {
			Name         string `json:"name"`
			Ready        bool   `json:"ready"`
			RestartCount int    `json:"restartCount"`
			State        struct {
				Waiting *struct {
					Reason string `json:"reason"`
				} `json:"waiting"`
			} `json:"state"`
		} `json:"containerStatuses"`
	} `json:"status"`
}

// k8sSafe: the alphabet of generated name parts (ReplicaSet hashes, pod suffixes): no vowels, no 0 / 1 / 3.
const k8sSafe = `[bcdfghjklmnpqrstvwxz2456789]`

// ofWorkload: pod names of workload (Deployment <name>-<hash>-<5>, DaemonSet / Job <name>-<5>, StatefulSet
// <name>-<n>).
func ofWorkload(podName, workload string) bool {
	re := regexp.MustCompile(`^` + regexp.QuoteMeta(workload) + `-(?:(?:` + k8sSafe + `{6,10}-)?` + k8sSafe + `{5}|[0-9]+)$`)
	return re.MatchString(podName)
}

// Container: one container's recent log lines (redacted).
type Container struct {
	Pod, Name string
	Previous  bool // the lines of the previous (terminated) instance
	Restarts  int
	Waiting   string
	Lines     []string
}

// Reader: fetches a workload's recent lines with a short cache (the AI's queries and the re-check of its claims ask
// the same workload several times within a diagnosis).
type Reader struct {
	F    Fetcher
	Tail int
	TTL  time.Duration // default 60s
	Now  func() time.Time

	mu    sync.Mutex
	cache map[string]cached
}

type cached struct {
	at time.Time
	cs []Container
}

func (r *Reader) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// Workload: the recent lines of the workload's containers: up to MaxPods pods (restarted / waiting / not ready first),
// each container's current lines and, when it restarted, its previous instance's.
func (r *Reader) Workload(ctx context.Context, namespace, workload string) ([]Container, error) {
	if !dnsRe.MatchString(namespace) || !nameRe.MatchString(workload) {
		return nil, fmt.Errorf("kubelogs: bad namespace / workload %q/%q", namespace, workload)
	}
	key := namespace + "/" + workload
	ttl := r.TTL
	if ttl <= 0 {
		ttl = time.Minute
	}
	r.mu.Lock()
	if c, ok := r.cache[key]; ok && r.now().Sub(c.at) < ttl {
		r.mu.Unlock()
		return c.cs, nil
	}
	r.mu.Unlock()
	raw, err := r.F.Pods(ctx, namespace)
	if err != nil {
		return nil, err
	}
	var list struct {
		Items []pod `json:"items"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("kubelogs: pods: %w", err)
	}
	type ranked struct {
		p     pod
		score int
	}
	var ps []ranked
	for _, p := range list.Items {
		if !ofWorkload(p.Metadata.Name, workload) {
			continue
		}
		s := 0
		for _, c := range p.Status.ContainerStatuses {
			s += c.RestartCount
			if c.State.Waiting != nil || !c.Ready {
				s += 1000
			}
		}
		ps = append(ps, ranked{p, s})
	}
	sort.SliceStable(ps, func(i, j int) bool {
		if ps[i].score != ps[j].score {
			return ps[i].score > ps[j].score
		}
		return ps[i].p.Metadata.Name < ps[j].p.Metadata.Name
	})
	tail := r.Tail
	if tail <= 0 {
		tail = DefaultTail
	}
	var out []Container
	for i, rp := range ps {
		if i >= MaxPods {
			break
		}
		for _, c := range rp.p.Status.ContainerStatuses {
			waiting := ""
			if c.State.Waiting != nil {
				waiting = c.State.Waiting.Reason
			}
			for _, prev := range []bool{false, true} {
				if prev && c.RestartCount == 0 {
					continue
				}
				b, err := r.F.Logs(ctx, namespace, rp.p.Metadata.Name, c.Name, prev, tail)
				if err != nil {
					continue // a container that never started has no logs: not an error of the diagnosis
				}
				out = append(out, Container{Pod: rp.p.Metadata.Name, Name: c.Name, Previous: prev, Restarts: c.RestartCount,
					Waiting: waiting, Lines: Redact(b)})
			}
		}
	}
	r.mu.Lock()
	if r.cache == nil {
		r.cache = map[string]cached{}
	}
	r.cache[key] = cached{at: r.now(), cs: out}
	r.mu.Unlock()
	return out, nil
}

var (
	inlineSecretRe = regexp.MustCompile(`(?i)((?:password|passwd|pwd|secret|token|api[_-]?key|access[_-]?key|private[_-]?key|credential|auth(?:orization)?)["']?\s*[:=]\s*)("[^"]*"|'[^']*'|[^\s,;&]+)`)
	authHeaderRe   = regexp.MustCompile(`(?i)\b(basic|bearer)\s+[A-Za-z0-9._~+/=-]{8,}`)
	connStringRe   = regexp.MustCompile(`(?i)\b(password|pwd)=([^\s;&]+)`)
)

// Redact: the log text as lines with secrets-like strings replaced (the regression fixtures' redaction — PEM keys,
// token formats, URL credentials, key: value lines — plus inline key=value / key: value, Authorization headers and
// connection strings), each line capped.
func Redact(b []byte) []string {
	text := regress.RedactText(string(b))
	var out []string
	sc := bufio.NewScanner(strings.NewReader(text))
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		l := strings.TrimRight(sc.Text(), "\r")
		l = inlineSecretRe.ReplaceAllString(l, "${1}***")
		l = authHeaderRe.ReplaceAllString(l, "$1 ***")
		l = connStringRe.ReplaceAllString(l, "$1=***")
		if r := []rune(l); len(r) > maxLine {
			l = string(r[:maxLine]) + "…"
		}
		out = append(out, l)
	}
	return out
}
