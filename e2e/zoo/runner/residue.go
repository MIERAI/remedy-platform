package main

// Scenario residue (2026-12-14). A scenario's cleanup is its own list of steps, run once when the scenario ends. Two
// ways it left objects behind that no reset removed:
//
//   - a delete step's name and namespace were not rendered (@NS@ stayed literal), so `--ignore-not-found` deleted
//     nothing and said so with exit 0: the helper pods a scenario names after its lane stayed, and the next run of the
//     same scenario on that lane failed to inject ("AlreadyExists");
//   - the API server was briefly unreachable when the cleanup ran (a fault that loads the API server, e.g. hundreds of
//     pods created at once), every step failed once and nothing tried again: an object outside the lanes (a namespace
//     the scenario made) stayed, and every later reset of every lane of that cluster failed the integrity check
//     ("added namespaces//…") until the cluster was rebuilt.
//
// What is here: delete steps are rendered; cleanup steps are retried while the error is a transport one; and before a
// fault goes in the runner writes a cleanup lease (<work>/pending-cleanup/<lane namespace>.json: the scenario's
// declared delete steps, rendered for its lane). The lease is removed when the cleanup ran without an error. A lease
// that is still there at a reset — the cleanup failed, or never ran (crash, cancelled batch) — is residue of that
// lane's scenario by construction, and the reset runs its deletes (waiting for the objects to go) before its gate and
// integrity check. A lease of a lane whose scenario is running in this process is never touched: only one runner works
// a cluster at a time (the zoo lock), so another lane's live fault is always one of this process's.

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// cleanupRetryWaits: the pauses before each retry of a cleanup step that failed for a transport reason (about two
// minutes in all: a single-node API server that is swamped by a burst of pods comes back within that).
var cleanupRetryWaits = []time.Duration{5 * time.Second, 15 * time.Second, 30 * time.Second, 60 * time.Second}

// sweepMaxAttempts: a lease whose deletes failed this many resets is dropped (logged): the integrity check still names
// what is left, a rebuild removes it.
const sweepMaxAttempts = 5

// transientErr: the error says the API server could not be reached or did not answer, not that the request was wrong.
func transientErr(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	for _, m := range []string{
		"Unable to connect to the server", "connection refused", "connection reset by peer", "broken pipe",
		"i/o timeout", "TLS handshake timeout", "http2: client connection lost", "websocket: close 1006",
		"the server is currently unable to handle the request", "ServiceUnavailable", "etcdserver: request timed out",
		"the server was unable to return a response in the time allotted", "TooManyRequests", "Too Many Requests",
		"unexpected EOF", ": EOF",
	} {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}

// retryTransient runs do, again after each of waits while it fails with a transient error.
func retryTransient(ctx context.Context, waits []time.Duration, sleep func(time.Duration), do func() error) error {
	err := do()
	for _, w := range waits {
		if !transientErr(err) || ctx.Err() != nil {
			return err
		}
		sleep(w)
		err = do()
	}
	return err
}

// clusterScoped: kinds kubectl deletes without a namespace (given one it warns, and the warning ends up in errors).
func clusterScoped(kind string) bool {
	k := strings.ToLower(strings.SplitN(kind, ".", 2)[0])
	switch k {
	case "namespace", "namespaces", "ns", "node", "nodes", "no", "persistentvolume", "persistentvolumes", "pv",
		"clusterrole", "clusterroles", "clusterrolebinding", "clusterrolebindings",
		"customresourcedefinition", "customresourcedefinitions", "crd", "crds",
		"storageclass", "storageclasses", "sc", "priorityclass", "priorityclasses", "pc",
		"validatingwebhookconfiguration", "validatingwebhookconfigurations",
		"mutatingwebhookconfiguration", "mutatingwebhookconfigurations":
		return true
	}
	return false
}

// deleteArgs: the kubectl arguments of a rendered delete step in lane namespace laneNS. wait: until the object is gone
// (bounded), else --wait=false (the scenario's own cleanup: the reset that follows waits for what matters).
func deleteArgs(d DeleteStep, laneNS string, wait bool) []string {
	var args []string
	if !clusterScoped(d.Kind) {
		n := d.Namespace
		if n == "" {
			n = laneNS
		}
		args = append(args, "-n", n)
	}
	args = append(args, "delete", d.Kind, d.Name, "--ignore-not-found")
	if wait {
		return append(args, "--wait=true", "--timeout=120s")
	}
	return append(args, "--wait=false")
}

// renderDelete: the step with @NS@ / @TAG@ rendered in its name and namespace.
func (r *runner) renderDelete(d DeleteStep) DeleteStep {
	return DeleteStep{Kind: d.Kind, Name: r.subst(d.Name), Namespace: r.subst(d.Namespace)}
}

// cleanupLease: what a lane's scenario declared it deletes when it ends, rendered for that lane.
type cleanupLease struct {
	Lane     string       `json:"lane"`
	Scenario string       `json:"scenario"`
	At       time.Time    `json:"at"`
	Deletes  []DeleteStep `json:"deletes"`
	Attempts int          `json:"sweep_attempts,omitempty"`
	LastErr  string       `json:"last_error,omitempty"`
}

var (
	residueMu   sync.Mutex
	activeLanes = map[string]string{} // lane namespace -> the scenario that has a fault in it (this process)
)

func (r *runner) leaseDir() string { return filepath.Join(r.work, "pending-cleanup") }

func leasePath(dir, lane string) string { return filepath.Join(dir, lane+".json") }

// readLeases: the leases of a lane file (nil when there is none).
func readLeases(path string) []cleanupLease {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var ls []cleanupLease
	if json.Unmarshal(b, &ls) != nil {
		log.Printf("residue: %s is not readable, ignored", path)
		return nil
	}
	return ls
}

func writeLeases(path string, ls []cleanupLease) error {
	if len(ls) == 0 {
		err := os.Remove(path)
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(ls, "", " ")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// putLease adds (or replaces, same scenario) a lease in the lane's file.
func putLease(path string, l cleanupLease) error {
	ls := readLeases(path)
	out := ls[:0]
	for _, o := range ls {
		if o.Scenario != l.Scenario {
			out = append(out, o)
		}
	}
	return writeLeases(path, append(out, l))
}

// dropLease removes the scenario's lease from the lane's file.
func dropLease(path, scenario string) error {
	ls := readLeases(path)
	out := ls[:0]
	for _, o := range ls {
		if o.Scenario != scenario {
			out = append(out, o)
		}
	}
	return writeLeases(path, out)
}

// beginFault: the lane now has a fault in it; its cleanup deletes are leased until the cleanup ran without an error.
func (r *runner) beginFault(s *Scenario) {
	residueMu.Lock()
	defer residueMu.Unlock()
	activeLanes[r.ns] = s.ID
	var ds []DeleteStep
	for _, st := range s.Cleanup {
		if st.Delete != nil {
			ds = append(ds, r.renderDelete(*st.Delete))
		}
	}
	if len(ds) == 0 || r.work == "" {
		return
	}
	if err := putLease(leasePath(r.leaseDir(), r.ns), cleanupLease{Lane: r.ns, Scenario: s.ID, At: time.Now().UTC(), Deletes: ds}); err != nil {
		log.Printf("%s: cleanup lease: %v", s.ID, err)
	}
}

// endFault: the scenario's cleanup ran; ok = without an error (the lease goes), else it stays for the next reset.
func (r *runner) endFault(s *Scenario, ok bool) {
	residueMu.Lock()
	defer residueMu.Unlock()
	delete(activeLanes, r.ns)
	if r.work == "" {
		return
	}
	if !ok {
		log.Printf("%s: cleanup did not finish: its deletes are left to the next reset (%s)", s.ID, leasePath(r.leaseDir(), r.ns))
		return
	}
	if err := dropLease(leasePath(r.leaseDir(), r.ns), s.ID); err != nil {
		log.Printf("%s: cleanup lease: %v", s.ID, err)
	}
}

// pendingLeases: the lanes whose lease file is free to sweep (the lane has no fault in it). Caller holds residueMu.
func (r *runner) pendingLeases() (free []string) {
	if r.work == "" {
		return nil
	}
	fs, _ := filepath.Glob(filepath.Join(r.leaseDir(), "*.json"))
	sort.Strings(fs)
	for _, f := range fs {
		lane := strings.TrimSuffix(filepath.Base(f), ".json")
		if _, busy := activeLanes[lane]; !busy && len(readLeases(f)) > 0 {
			free = append(free, lane)
		}
	}
	return free
}

// sweepResidue runs the deletes of every lease whose lane has no fault in it now (this lane's, and the other lanes'
// that are between scenarios), waiting for each object to go. del runs one rendered delete (kubectl args). It returns
// what it did, for the log and clean.json.
func sweepResidue(ctx context.Context, dir string, busy func(lane string) bool, del func([]string) error, sleep func(time.Duration)) []string {
	fs, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	sort.Strings(fs)
	var did []string
	for _, f := range fs {
		lane := strings.TrimSuffix(filepath.Base(f), ".json")
		if busy(lane) {
			continue
		}
		var keep []cleanupLease
		for _, l := range readLeases(f) {
			var errs []string
			for _, d := range l.Deletes {
				err := retryTransient(ctx, cleanupRetryWaits, sleep, func() error { return del(deleteArgs(d, l.Lane, true)) })
				what := fmt.Sprintf("%s %s/%s", d.Kind, d.Namespace, d.Name)
				if clusterScoped(d.Kind) {
					what = d.Kind + " " + d.Name
				}
				if err != nil {
					errs = append(errs, what+": "+err.Error())
				} else {
					did = append(did, fmt.Sprintf("residue of %s [%s]: deleted %s", l.Scenario, l.Lane, what))
				}
			}
			if len(errs) == 0 {
				continue
			}
			l.Attempts++
			l.LastErr = tail(strings.Join(errs, "; "), 600)
			if l.Attempts >= sweepMaxAttempts {
				did = append(did, fmt.Sprintf("residue of %s [%s]: given up after %d resets: %s", l.Scenario, l.Lane, l.Attempts, l.LastErr))
				continue
			}
			did = append(did, fmt.Sprintf("residue of %s [%s]: not all deleted (attempt %d): %s", l.Scenario, l.Lane, l.Attempts, l.LastErr))
			keep = append(keep, l)
		}
		if err := writeLeases(f, keep); err != nil {
			did = append(did, "residue: "+err.Error())
		}
	}
	return did
}

// sweepLeases: sweepResidue for this runner (under residueMu: a lane that starts a fault waits for the sweep).
func (r *runner) sweepLeases(ctx context.Context) []string {
	if r.work == "" {
		return nil
	}
	residueMu.Lock()
	defer residueMu.Unlock()
	if len(r.pendingLeases()) == 0 {
		return nil
	}
	did := sweepResidue(ctx, r.leaseDir(), func(lane string) bool { _, b := activeLanes[lane]; return b },
		func(args []string) error { _, err := r.kubectl(ctx, args...); return err }, time.Sleep)
	for _, d := range did {
		log.Printf("reset: %s", d)
	}
	return did
}
