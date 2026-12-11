package main

// The clean stamp: how a reset can be skipped without trusting the gate alone (2026-12-11).
//
// The gate (clean.go) answers "is the room clean now": the database against its baseline, nothing undeclared, no old
// events, no alert, enough host. It does not answer "is everything else the same as after a reset": a changed
// Deployment spec, a replaced pod, a gitops repo that is not at the baseline, a chaos object. A reset does all of
// those. So a reset may be skipped only when ALL of the following hold, and every other case does the whole reset:
//
//  1. a stamp exists that a finished reset+gate of this runner wrote for THIS cluster and namespace (schema version,
//     cluster, namespace, the baseline commit) and it is not older than ZOO_RESET_SKIP_MAX_AGE (default 5m: the database
//     and the pods must not be much older than after a full reset, about 1-3 minutes at the injection, because the load
//     keeps writing and their age is part of the evidence; a chain of batches uses stamps seconds old);
//  2. nothing mutated the room since: the stamp is removed by the next reset and by the scenario that takes the room
//     (a crash in between leaves no stamp), and the gitops tree of the lane equals the baseline and is committed on main;
//  3. no chaos object, no load spike;
//  4. the pods are exactly the ones of the stamp (same names and UIDs, no restarts, all ready, Job pods aside);
//  5. `kubectl diff -k` of the lane's overlay against the live namespace finds nothing (exit code 0);
//  6. the gate passes now, with the sweep time of the stamp as its "before".
//
// Off unless ZOO_RESET_SKIP is on: the skip is released after the detection times of skipped and full resets were
// compared (research notes), never by reasoning alone.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const stampVersion = 1

// cleanStamp: the state a finished reset + clean gate left behind.
type cleanStamp struct {
	Version  int       `json:"version"`
	Cluster  string    `json:"cluster"`
	NS       string    `json:"ns"`
	At       time.Time `json:"at"`    // when the gate passed
	Swept    time.Time `json:"swept"` // the reset's sweep time: the gate's "before"
	Baseline string    `json:"baseline"`
	Pods     []string  `json:"pods"` // "name/uid" of the pods that are not Job pods
}

// skipEnabled: ZOO_RESET_SKIP=on (also 1, true, yes).
func skipEnabled() bool {
	switch strings.ToLower(os.Getenv("ZOO_RESET_SKIP")) {
	case "on", "1", "true", "yes":
		return true
	}
	return false
}

func skipMaxAge() time.Duration {
	if d, err := time.ParseDuration(os.Getenv("ZOO_RESET_SKIP_MAX_AGE")); err == nil && d > 0 {
		return d
	}
	return 5 * time.Minute
}

// skipAge: how old the clean stamp of this lane may be.
func (r *runner) skipAge() time.Duration {
	if r.maxAge > 0 {
		return r.maxAge
	}
	return skipMaxAge()
}

func (r *runner) stampPath() string { return filepath.Join(r.work, "clean-stamp-"+r.ns+".json") }

// dropStamp: the room is about to change (a reset starts, a scenario takes the room). Idempotent.
func (r *runner) dropStamp() {
	if err := os.Remove(r.stampPath()); err != nil && !os.IsNotExist(err) {
		log.Printf("stamp: remove: %v", err)
	}
}

func (r *runner) readStamp() *cleanStamp {
	b, err := os.ReadFile(r.stampPath())
	if err != nil {
		return nil
	}
	var s cleanStamp
	if json.Unmarshal(b, &s) != nil {
		return nil
	}
	return &s
}

// stampVerdict: why a stamp cannot be used ("" = usable). Pure: the checks that need the cluster feed their results in.
func stampVerdict(st *cleanStamp, now time.Time, maxAge time.Duration, cluster, namespace, baseline string, pods []string) string {
	switch {
	case st == nil:
		return "no stamp"
	case st.Version != stampVersion:
		return fmt.Sprintf("stamp version %d, want %d", st.Version, stampVersion)
	case st.Cluster != cluster:
		return "stamp of another cluster " + st.Cluster
	case st.NS != namespace:
		return "stamp of another namespace " + st.NS
	case baseline == "" || st.Baseline != baseline:
		return "the baseline commit changed"
	case st.At.After(now.Add(time.Minute)):
		return "stamp from the future"
	case now.Sub(st.At) > maxAge:
		return fmt.Sprintf("stamp is %s old (max %s)", now.Sub(st.At).Round(time.Second), maxAge)
	}
	a, b := append([]string(nil), st.Pods...), append([]string(nil), pods...)
	sort.Strings(a)
	sort.Strings(b)
	if strings.Join(a, ",") != strings.Join(b, ",") {
		return "the pods are not the ones of the stamp: " + podsDiff(a, b)
	}
	return ""
}

func podsDiff(was, now []string) string {
	in := func(s []string) map[string]bool {
		m := map[string]bool{}
		for _, x := range s {
			m[x] = true
		}
		return m
	}
	w, n := in(was), in(now)
	var gone, added []string
	for _, x := range was {
		if !n[x] {
			gone = append(gone, strings.SplitN(x, "/", 2)[0])
		}
	}
	for _, x := range now {
		if !w[x] {
			added = append(added, strings.SplitN(x, "/", 2)[0])
		}
	}
	return fmt.Sprintf("gone %v, new %v", gone, added)
}

// pods: "name/uid" of the lane's pods that are not Job pods. restless lists pods with restarts or not ready.
func (r *runner) podSet(ctx context.Context) (pods, restless []string, err error) {
	out, err := r.kubectl(ctx, "-n", r.ns, "get", "pods", "-o",
		`jsonpath={range .items[*]}{.metadata.name} {.metadata.uid} {.metadata.ownerReferences[0].kind} {.metadata.deletionTimestamp} {range .status.containerStatuses[*]}{.restartCount}:{.ready};{end}{"\n"}{end}`)
	if err != nil {
		return nil, nil, err
	}
	return parsePodSet(out)
}

func parsePodSet(out string) (pods, restless []string, err error) {
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) < 3 {
			continue
		}
		name, uid, owner := f[0], f[1], f[2]
		if owner == "Job" {
			continue
		}
		pods = append(pods, name+"/"+uid)
		rest := strings.Join(f[3:], " ")
		if strings.Contains(rest, "T") && strings.Contains(rest, "Z") { // a deletionTimestamp: the pod is going away
			restless = append(restless, name+" (terminating)")
			continue
		}
		for _, cs := range strings.Split(strings.TrimSpace(rest[strings.LastIndex(rest, " ")+1:]), ";") {
			if cs == "" {
				continue
			}
			if !strings.HasPrefix(cs, "0:true") {
				restless = append(restless, name+" ("+cs+")")
			}
		}
	}
	sort.Strings(pods)
	return pods, restless, nil
}

// kubectlDiff: exit code 0 = the live namespace equals the rendered baseline overlay of the lane.
func (r *runner) kubectlDiff(ctx context.Context) (clean bool, out string, err error) {
	out, err = r.kubectl(ctx, "diff", "-k", filepath.Join(r.gitops(), "storefront", "overlays", r.lane.env))
	if err == nil {
		return true, "", nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 {
		return false, diffSummary(out, 300), nil
	}
	return false, "", err
}

// skipCheck: the stamp when this room needs no reset, else why not.
func (r *runner) skipCheck(ctx context.Context) (*cleanStamp, string) {
	st := r.readStamp()
	if st == nil {
		return nil, "no stamp"
	}
	base, err := r.git(ctx, "rev-parse", "baseline^{commit}")
	if err != nil {
		return nil, "baseline: " + err.Error()
	}
	pods, restless, err := r.podSet(ctx)
	if err != nil {
		return nil, "pods: " + err.Error()
	}
	if why := stampVerdict(st, time.Now(), r.skipAge(), wantContext, r.ns, strings.TrimSpace(base), pods); why != "" {
		return nil, why
	}
	if len(restless) > 0 {
		return nil, "pods with restarts or not ready: " + strings.Join(restless, ", ")
	}
	r.gitMu.Lock()
	why := func() string {
		if s, err := r.git(ctx, "status", "--porcelain"); err != nil || s != "" {
			return fmt.Sprintf("the gitops repo is not clean: %q %v", s, err)
		}
		if b, _ := r.git(ctx, "rev-parse", "--abbrev-ref", "HEAD"); b != "main" {
			return "the gitops repo has " + b + " checked out, not main"
		}
		if _, err := r.git(ctx, append([]string{"diff", "--quiet", "baseline", "--"}, r.lane.paths()...)...); err != nil {
			return "the gitops tree differs from the baseline"
		}
		return ""
	}()
	r.gitMu.Unlock()
	if why != "" {
		return nil, why
	}
	if chaos, err := r.kubectl(ctx, "-n", r.ns, "get", "stresschaos,networkchaos,podchaos", "-o", "name"); err != nil {
		return nil, "chaos: " + err.Error()
	} else if strings.TrimSpace(chaos) != "" {
		return nil, "chaos objects: " + strings.Join(strings.Fields(chaos), " ")
	}
	if spike, _ := r.kubectl(ctx, "-n", loadNS, "get", "deployment", "spike", "--ignore-not-found", "-o", "name"); strings.TrimSpace(spike) != "" {
		return nil, "a load spike is running"
	}
	clean, out, err := r.kubectlDiff(ctx)
	if err != nil {
		return nil, "diff: " + err.Error()
	}
	if !clean {
		return nil, "the namespace differs from the baseline overlay: " + strings.Join(strings.Fields(out), " ")
	}
	return st, ""
}

// writeStamp: after a reset and a clean gate (atomic: a stamp is never half written).
func (r *runner) writeStamp(ctx context.Context, swept time.Time) {
	base, err := r.git(ctx, "rev-parse", "baseline^{commit}")
	if err != nil {
		log.Printf("stamp: baseline: %v", err)
		return
	}
	pods, restless, err := r.podSet(ctx)
	if err != nil || len(restless) > 0 {
		log.Printf("stamp: not written (pods: %v, restless: %v)", err, restless)
		return
	}
	b, _ := json.MarshalIndent(cleanStamp{Version: stampVersion, Cluster: wantContext, NS: r.ns, At: time.Now().UTC(),
		Swept: swept.UTC(), Baseline: strings.TrimSpace(base), Pods: pods}, "", " ")
	tmp := r.stampPath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		log.Printf("stamp: %v", err)
		return
	}
	if err := os.Rename(tmp, r.stampPath()); err != nil {
		log.Printf("stamp: %v", err)
	}
}

// diffSummary: the changed lines of a unified diff (headers and context dropped), cut to max bytes.
func diffSummary(diff string, max int) string {
	var ch []string
	for _, l := range strings.Split(diff, "\n") {
		if (strings.HasPrefix(l, "+") || strings.HasPrefix(l, "-")) && !strings.HasPrefix(l, "+++") && !strings.HasPrefix(l, "---") {
			ch = append(ch, strings.TrimSpace(l))
		}
	}
	s := strings.Join(ch, " | ")
	if len(s) > max {
		s = s[:max] + "…"
	}
	return s
}
