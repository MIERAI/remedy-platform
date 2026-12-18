package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"
)

// A clean exam room. v4 (2026-12-06) showed one scenario's state reaching the next one's evidence: the database kept
// an exhausted sequence, an added constraint, idle-in-transaction sessions; a Job that could not pull its image and a
// Chaos Mesh schedule stayed in the namespace. Undoing each change by hand never covers the next new fault, so:
//
//   - state is rebuilt, not undone: every workload that keeps data on a PersistentVolumeClaim (the zoo's Postgres)
//     starts from an empty volume at every reset — initdb, then the apps' own migrations, is the seed. Server
//     parameters (ALTER SYSTEM), roles, sequences, constraints, triggers, sessions and locks all go with the volume;
//   - the namespace holds what the gitops repo declares and nothing else: anything else without an owner is deleted
//     (declared vs actual, never a list of scenario names), and so is every Job that was there before the reset;
//   - before an injection the room is checked (gate): the database against its baseline fingerprint, sequences with
//     room left, no long transactions or lock waits, nothing undeclared, no event from before the reset (Kubernetes
//     keeps them an hour, also of deleted objects), no alert firing or pending, enough memory and disk on the host. Not clean → one more reset; still not clean → the scenario is invalid (recorded), never run.

// The zoo's database (storefront v1: one Postgres Deployment, user and database app).
const (
	dbDeploy = "postgres"
	dbUser   = "app"
	dbName   = "app"
)

// outOnly: stdout of a command (stderr kept apart: kubectl warnings must not end up in JSON).
func (r *runner) outOnly(ctx context.Context, stdin, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	c := exec.CommandContext(ctx, name, args...)
	if stdin != "" {
		c.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	c.Stdout, c.Stderr = &stdout, &stderr
	if err := c.Run(); err != nil {
		return stdout.String(), fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, tail(strings.TrimSpace(stderr.String()), 600))
	}
	return stdout.String(), nil
}

// psql runs SQL in the zoo's database (unaligned, tuples only, fields separated by |).
func (r *runner) psql(ctx context.Context, sql string) (string, error) {
	out, err := r.outOnly(ctx, sql, "kubectl", "-n", r.ns, "exec", "-i", "deploy/"+dbDeploy, "--",
		"psql", "-U", dbUser, "-d", dbName, "-AtqX", "-v", "ON_ERROR_STOP=1", "-F", "|")
	return strings.TrimSpace(out), err
}

// ---------------------------------------------------------------- rebuild

type volumeWorkload struct {
	name     string
	replicas int
	claims   []string
}

// volumeWorkloads: the Deployments of the namespace that mount a PersistentVolumeClaim.
func (r *runner) volumeWorkloads(ctx context.Context) ([]volumeWorkload, error) {
	out, err := r.outOnly(ctx, "", "kubectl", "-n", r.ns, "get", "deploy", "-o",
		`jsonpath={range .items[*]}{.metadata.name}{"\t"}{.spec.replicas}{"\t"}{range .spec.template.spec.volumes[*]}{.persistentVolumeClaim.claimName}{" "}{end}{"\n"}{end}`)
	if err != nil {
		return nil, err
	}
	var ws []volumeWorkload
	for _, l := range strings.Split(out, "\n") {
		f := strings.Split(l, "\t")
		if len(f) < 3 || strings.TrimSpace(f[2]) == "" {
			continue
		}
		n, _ := strconv.Atoi(f[1])
		ws = append(ws, volumeWorkload{name: f[0], replicas: n, claims: strings.Fields(f[2])})
	}
	return ws, nil
}

// dropVolumes: scale the volume workloads to 0 and delete their claims (local-path deletes the data with them); the
// apply that follows creates empty ones. Returns the workloads, to scale back what the manifests leave at 0.
func (r *runner) dropVolumes(ctx context.Context) ([]volumeWorkload, error) {
	ws, err := r.volumeWorkloads(ctx)
	if err != nil {
		return nil, err
	}
	for _, w := range ws {
		log.Printf("reset: rebuilding %s from an empty volume (%s)", w.name, strings.Join(w.claims, " "))
		if _, err := r.kubectl(ctx, "-n", r.ns, "scale", "deploy/"+w.name, "--replicas=0"); err != nil {
			return nil, err
		}
		for _, c := range w.claims {
			if _, err := r.kubectl(ctx, "-n", r.ns, "delete", "pvc", c, "--ignore-not-found", "--wait=false"); err != nil {
				return nil, err
			}
		}
	}
	for _, w := range ws {
		for _, c := range w.claims {
			// the claim goes once no pod uses it (pvc-protection)
			if _, err := r.kubectl(ctx, "-n", r.ns, "wait", "--for=delete", "pvc/"+c, "--timeout=150s"); err != nil && !strings.Contains(err.Error(), "NotFound") {
				return nil, fmt.Errorf("volume %s not deleted: %w", c, err)
			}
		}
	}
	return ws, nil
}

// restoreReplicas: a volume workload the apply left at 0 (a manifest without replicas) goes back to its count.
func (r *runner) restoreReplicas(ctx context.Context, ws []volumeWorkload) {
	now, err := r.volumeWorkloads(ctx)
	if err != nil {
		log.Printf("reset: %v", err)
	}
	cur := map[string]int{}
	for _, w := range now {
		cur[w.name] = w.replicas
	}
	for _, w := range ws {
		if c, ok := cur[w.name]; ok && c == 0 && w.replicas > 0 {
			if _, err := r.kubectl(ctx, "-n", r.ns, "scale", "deploy/"+w.name, fmt.Sprintf("--replicas=%d", w.replicas)); err != nil {
				log.Printf("reset: %v", err)
			}
		}
	}
}

// terminateSessions: no session survives the reset (pods of deleted workloads may still hold one while they stop).
func (r *runner) terminateSessions(ctx context.Context) {
	if _, err := r.psql(ctx, `SELECT count(pg_terminate_backend(pid)) FROM pg_stat_activity
		WHERE backend_type = 'client backend' AND pid <> pg_backend_pid()`); err != nil {
		log.Printf("reset: terminate sessions: %v", err)
	}
}

// ---------------------------------------------------------------- declared vs actual

type kobj struct {
	APIVersion string  `json:"apiVersion"`
	Kind       string  `json:"kind"`
	Metadata   k8sMeta `json:"metadata"`
	Type       string  `json:"type"` // Secret
}

// objKey: group/Kind/name (the API version left out: autoscaling/v1 and v2 are the same object).
func objKey(apiVersion, kind, name string) string {
	g := ""
	if i := strings.Index(apiVersion, "/"); i >= 0 {
		g = apiVersion[:i]
	}
	return g + "/" + kind + "/" + name
}

func (o kobj) ref() string {
	g := ""
	if i := strings.Index(o.APIVersion, "/"); i >= 0 {
		g = "." + o.APIVersion[:i]
	}
	return strings.ToLower(o.Kind) + g + "/" + o.Metadata.Name
}

// declared: the objects the lane's overlay renders (what Argo CD would own).
func (r *runner) declared(ctx context.Context) (map[string]bool, error) {
	out, err := r.outOnly(ctx, "", "kubectl", "kustomize", filepath.Join(r.gitops(), "storefront", "overlays", r.lane.env))
	if err != nil {
		return nil, err
	}
	return parseDeclared(out)
}

func parseDeclared(manifests string) (map[string]bool, error) {
	set := map[string]bool{}
	dec := yaml.NewDecoder(strings.NewReader(manifests))
	for {
		var d struct {
			APIVersion string `yaml:"apiVersion"`
			Kind       string `yaml:"kind"`
			Metadata   struct {
				Name string `yaml:"name"`
			} `yaml:"metadata"`
		}
		if err := dec.Decode(&d); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
		if d.Kind != "" {
			set[objKey(d.APIVersion, d.Kind, d.Metadata.Name)] = true
		}
	}
	return set, nil
}

// skipKinds: listed resources that are never declared and never a scenario's leftover (made by the control plane).
var skipKinds = map[string]bool{
	"events": true, "events.events.k8s.io": true, "endpoints": true, "endpointslices.discovery.k8s.io": true,
	"controllerrevisions.apps": true, "leases.coordination.k8s.io": true,
}

func (r *runner) namespacedKinds(ctx context.Context) ([]string, error) {
	out, err := r.outOnly(ctx, "", "kubectl", "api-resources", "--verbs=list,delete", "--namespaced", "-o", "name")
	if err != nil {
		return nil, err
	}
	var ks []string
	for _, k := range strings.Fields(out) {
		if !skipKinds[k] && !strings.HasSuffix(k, ".metrics.k8s.io") {
			ks = append(ks, k)
		}
	}
	return ks, nil
}

// leftover: why an object of the namespace should not be there ("" = it should). Owned objects go with their
// owner, except Jobs: a Job made before the reset (by an undeclared owner or by a declared CronJob with the old
// template) is the last scenario's.
func leftover(o kobj, declared map[string]bool, before time.Time) string {
	if o.Kind == "Job" && !before.IsZero() && o.Metadata.CreationTime.Before(before) {
		return "made before the reset"
	}
	if len(o.Metadata.OwnerReferences) > 0 || declared[objKey(o.APIVersion, o.Kind, o.Metadata.Name)] {
		return ""
	}
	switch {
	case o.Kind == "ServiceAccount" && o.Metadata.Name == "default",
		o.Kind == "ConfigMap" && o.Metadata.Name == "kube-root-ca.crt",
		o.Kind == "Secret" && o.Type == "kubernetes.io/service-account-token":
		return ""
	}
	return "not in the gitops repo"
}

// undeclared: the objects of the namespace that should not be there, with the reason.
func (r *runner) undeclared(ctx context.Context, before time.Time) (map[string]string, error) {
	decl, err := r.declared(ctx)
	if err != nil {
		return nil, err
	}
	kinds, err := r.namespacedKinds(ctx)
	if err != nil {
		return nil, err
	}
	out, err := r.outOnly(ctx, "", "kubectl", "-n", r.ns, "get", strings.Join(kinds, ","), "-o", "json")
	if err != nil {
		return nil, err
	}
	var list struct {
		Items []kobj `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return nil, err
	}
	found := map[string]string{}
	for _, o := range list.Items {
		if why := leftover(o, decl, before); why != "" {
			found[o.ref()] = why
		}
	}
	return found, nil
}

// sweep deletes what undeclared finds (with its dependents, waiting for them).
func (r *runner) sweep(ctx context.Context, before time.Time) {
	found, err := r.undeclared(ctx, before)
	if err != nil {
		log.Printf("reset: sweep: %v", err)
		return
	}
	refs := make([]string, 0, len(found))
	for ref, why := range found {
		log.Printf("reset: deleting %s (%s)", ref, why)
		refs = append(refs, ref)
	}
	sort.Strings(refs)
	if len(refs) == 0 {
		return
	}
	if _, err := r.kubectl(ctx, append([]string{"-n", r.ns, "delete", "--ignore-not-found", "--cascade=foreground", "--timeout=90s"}, refs...)...); err != nil {
		log.Printf("reset: sweep: %v", err)
	}
}

// ---------------------------------------------------------------- database

// dbFingerprint: everything of the database a scenario could change that is not row data — the schema dump
// (tables, column types, sequences with their options, constraints, indexes, triggers, functions), server
// parameters (also ALTER SYSTEM not applied yet), per-role / per-database settings, roles and connection limits.
func (r *runner) dbFingerprint(ctx context.Context) (string, error) {
	dump, err := r.outOnly(ctx, "", "kubectl", "-n", r.ns, "exec", "deploy/"+dbDeploy, "--", "pg_dump", "-U", dbUser, "-d", dbName, "--schema-only", "--no-comments")
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, l := range strings.Split(dump, "\n") {
		t := strings.TrimSpace(l)
		// pg_dump 16.10+: \restrict with a random key; SET / set_config are session preamble
		if t == "" || strings.HasPrefix(t, "--") || strings.HasPrefix(t, `\restrict`) || strings.HasPrefix(t, `\unrestrict`) ||
			strings.HasPrefix(t, "SET ") || strings.HasPrefix(t, "SELECT pg_catalog.set_config") {
			continue
		}
		b.WriteString(l + "\n")
	}
	cat, err := r.psql(ctx, `
SELECT 'setting', name, setting FROM pg_settings WHERE source NOT IN ('default', 'client', 'session', 'override') ORDER BY name;
SELECT 'file', name, setting, applied FROM pg_file_settings ORDER BY sourcefile, sourceline;
SELECT 'dbrole', coalesce(d.datname, '*'), coalesce(ro.rolname, '*'), array_to_string(s.setconfig, ',')
  FROM pg_db_role_setting s LEFT JOIN pg_database d ON d.oid = s.setdatabase LEFT JOIN pg_roles ro ON ro.oid = s.setrole ORDER BY 2, 3;
SELECT 'role', rolname, rolsuper, rolcanlogin, rolconnlimit, coalesce(rolvaliduntil::text, '') FROM pg_roles WHERE rolname !~ '^pg_' ORDER BY 2;
SELECT 'database', datname, datallowconn, datconnlimit FROM pg_database ORDER BY 2;`)
	if err != nil {
		return "", err
	}
	b.WriteString(cat + "\n")
	return b.String(), nil
}

func (r *runner) dbBaselinePath() string {
	return filepath.Join(r.work, "db-baseline", r.tag+".txt")
}

// dbProblems: how the database differs from the baseline. The first fingerprint taken right after a rebuild
// becomes the baseline of this storefront build (reset rebuilds the database before every gate).
func (r *runner) dbProblems(ctx context.Context) []string {
	var ps []string
	fp, err := r.dbFingerprint(ctx)
	if err != nil {
		return []string{"database: " + err.Error()}
	}
	base, err := os.ReadFile(r.dbBaselinePath())
	switch {
	case errors.Is(err, os.ErrNotExist):
		werr := os.MkdirAll(filepath.Dir(r.dbBaselinePath()), 0o755)
		if werr == nil {
			werr = os.WriteFile(r.dbBaselinePath(), []byte(fp), 0o644)
		}
		if werr != nil {
			ps = append(ps, "database baseline: "+werr.Error())
		} else {
			log.Printf("gate: database baseline recorded (%s)", r.dbBaselinePath())
		}
	case err != nil:
		ps = append(ps, "database baseline: "+err.Error())
	case string(base) != fp:
		ps = append(ps, "database differs from its baseline: "+fpDiff(string(base), fp))
	}
	// sequences: room left, measured against the column's type as well (an int column on a bigint sequence)
	seq, err := r.psql(ctx, `
SELECT s.schemaname || '.' || s.sequencename, coalesce(s.last_value, 0),
       least(s.max_value, coalesce(min(CASE t.typname WHEN 'int2' THEN 32767 WHEN 'int4' THEN 2147483647 END), s.max_value))
  FROM pg_sequences s
  LEFT JOIN pg_depend d ON d.classid = 'pg_class'::regclass AND d.objid = (quote_ident(s.schemaname) || '.' || quote_ident(s.sequencename))::regclass AND d.deptype IN ('a', 'i')
  LEFT JOIN pg_attribute a ON a.attrelid = d.refobjid AND a.attnum = d.refobjsubid
  LEFT JOIN pg_type t ON t.oid = a.atttypid
 GROUP BY 1, 2, s.max_value`)
	if err != nil {
		ps = append(ps, "sequences: "+err.Error())
	}
	for _, l := range strings.Split(seq, "\n") {
		f := strings.Split(l, "|")
		if len(f) != 3 {
			continue
		}
		last, _ := strconv.ParseFloat(f[1], 64)
		lim, _ := strconv.ParseFloat(f[2], 64)
		if lim > 0 && last/lim > 0.5 {
			ps = append(ps, fmt.Sprintf("sequence %s used %.0f%% (%s of %s)", f[0], 100*last/lim, f[1], f[2]))
		}
	}
	// sessions: long or idle-in-transaction, lock waits, prepared transactions
	act, err := r.psql(ctx, `
SELECT 'session', pid, state, extract(epoch FROM now() - coalesce(xact_start, state_change))::int, left(query, 80)
  FROM pg_stat_activity
 WHERE backend_type = 'client backend' AND pid <> pg_backend_pid()
   AND ((state LIKE 'idle in transaction%' AND now() - state_change > interval '10 seconds') OR now() - xact_start > interval '30 seconds');
SELECT 'lockwait', count(*) FROM pg_locks WHERE NOT granted HAVING count(*) > 0;
SELECT 'prepared', count(*) FROM pg_prepared_xacts HAVING count(*) > 0;`)
	if err != nil {
		ps = append(ps, "sessions: "+err.Error())
	}
	for _, l := range strings.Split(act, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			ps = append(ps, "database "+l)
		}
	}
	return ps
}

// fpDiff: the first lines that differ (enough to tell what changed in a log line).
func fpDiff(a, b string) string {
	al, bl := lineSet(a), lineSet(b)
	var out []string
	for _, l := range strings.Split(b, "\n") {
		if l != "" && !al[l] {
			out = append(out, "+"+strings.TrimSpace(l))
		}
	}
	for _, l := range strings.Split(a, "\n") {
		if l != "" && !bl[l] {
			out = append(out, "-"+strings.TrimSpace(l))
		}
	}
	if len(out) > 6 {
		out = append(out[:6], fmt.Sprintf("… %d more", len(out)-6))
	}
	h := sha256.Sum256([]byte(b))
	return strings.Join(out, "; ") + " (fingerprint " + hex.EncodeToString(h[:4]) + ")"
}

func lineSet(s string) map[string]bool {
	m := map[string]bool{}
	for _, l := range strings.Split(s, "\n") {
		m[l] = true
	}
	return m
}

// ---------------------------------------------------------------- host resources

// minFreeMemPct / minFreeDiskGiB: below these the host is too short to run a scenario (ZOO_MIN_FREE_MEM percent,
// ZOO_MIN_FREE_DISK GiB of the work dir's file system); the gate waits up to ZOO_RESOURCE_WAIT for them.
func envFloat(k string, def float64) float64 {
	if v, err := strconv.ParseFloat(os.Getenv(k), 64); err == nil {
		return v
	}
	return def
}

// memFreePct: free memory of the host in percent (macOS: memory_pressure; Linux: MemAvailable). -1 = unknown.
func memFreePct() float64 {
	switch runtime.GOOS {
	case "darwin":
		out, err := exec.Command("memory_pressure", "-Q").Output()
		if err != nil {
			return -1
		}
		for _, l := range strings.Split(string(out), "\n") {
			if i := strings.Index(l, "free percentage:"); i >= 0 {
				v, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(l[i+len("free percentage:"):]), "%")), 64)
				if err == nil {
					return v
				}
			}
		}
	case "linux":
		b, err := os.ReadFile("/proc/meminfo")
		if err != nil {
			return -1
		}
		var total, avail float64
		for _, l := range strings.Split(string(b), "\n") {
			f := strings.Fields(l)
			if len(f) >= 2 {
				v, _ := strconv.ParseFloat(f[1], 64)
				switch f[0] {
				case "MemTotal:":
					total = v
				case "MemAvailable:":
					avail = v
				}
			}
		}
		if total > 0 {
			return 100 * avail / total
		}
	}
	return -1
}

func diskFreeGiB(dir string) float64 {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return -1
	}
	return float64(st.Bavail*uint64(st.Bsize)) / (1 << 30)
}

func (r *runner) resourceProblems() []string {
	var ps []string
	if m, min := memFreePct(), envFloat("ZOO_MIN_FREE_MEM", 10); m >= 0 && m < min {
		ps = append(ps, fmt.Sprintf("host memory free %.0f%% < %.0f%%", m, min))
	}
	if d, min := diskFreeGiB(r.work), envFloat("ZOO_MIN_FREE_DISK", 5); d >= 0 && d < min {
		ps = append(ps, fmt.Sprintf("disk free %.1f GiB < %.0f GiB", d, min))
	}
	return ps
}

// waitResources: pause until the host has the memory and disk (ZOO_RESOURCE_WAIT, default 30m).
func (r *runner) waitResources(ctx context.Context) []string {
	wait, err := time.ParseDuration(os.Getenv("ZOO_RESOURCE_WAIT"))
	if err != nil {
		wait = 30 * time.Minute
	}
	deadline := time.Now().Add(wait)
	for {
		ps := r.resourceProblems()
		if len(ps) == 0 || time.Now().After(deadline) || ctx.Err() != nil {
			return ps
		}
		log.Printf("gate: waiting for the host: %s", strings.Join(ps, ", "))
		time.Sleep(30 * time.Second)
	}
}

// ---------------------------------------------------------------- gate

// alertsIn: alerts of the namespace in these states (firing|pending).
func (r *runner) alertsIn(states string, since time.Time) ([]string, error) {
	ss, err := r.query(`ALERTS{alertstate=~"` + states + `",namespace="` + r.ns + `"}`)
	if err != nil {
		return nil, err
	}
	if !since.IsZero() {
		hist := false
		for _, s := range ss {
			hist = hist || historyAlerts[s.Metric["alertname"]]
		}
		if hist { // when did each become active
			if fs, err := r.query(`ALERTS_FOR_STATE{namespace="` + r.ns + `"}`); err == nil {
				var dropped []string
				ss, dropped = dropStaleHistory(ss, fs, since)
				if len(dropped) > 0 {
					log.Printf("alerts: %s compare with the hour before the reset and became active before it: not counted", strings.Join(dropped, ", "))
				}
			}
		}
	}
	set := map[string]bool{}
	for _, s := range ss {
		k := s.Metric["alertname"]
		for _, l := range []string{"slo", "pod", "deployment", "job_name", "container"} {
			if v := s.Metric[l]; v != "" {
				k += " " + l + "=" + v
				break
			}
		}
		if states != "firing" {
			k += " (" + s.Metric["alertstate"] + ")"
		}
		set[k] = true
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out, nil
}

// historyAlerts: alerts whose condition compares the present with the previous hour (deploy/alerts: the median of the
// hour before, 15 minutes offset). After a load the reset itself removed (2026-12-12: 25 orders a second for 8 hours
// into lane zoob, deleted at the reset) the present is "a drop" for about half an hour: nothing is wrong with the
// cluster, but the quiet wait and the gate kept three clusters out of work for that long.
var historyAlerts = map[string]bool{"RemedyServiceTrafficDrop": true, "RemedyNamespaceTrafficDrop": true, "RemedyConsumerThroughputDrop": true}

func alertID(m map[string]string) string {
	var kv []string
	for k, v := range m {
		if k != "__name__" && k != "alertstate" {
			kv = append(kv, k+"="+v)
		}
	}
	sort.Strings(kv)
	return strings.Join(kv, ",")
}

// dropStaleHistory: the alerts without those of historyAlerts that became active (ALERTS_FOR_STATE: the value is the
// activation time) before since. A history alert that became active after the reset is a real one and stays; so does
// one whose activation time is unknown.
func dropStaleHistory(alerts, forState []series, since time.Time) (kept []series, dropped []string) {
	active := map[string]float64{}
	for _, f := range forState {
		if len(f.Value) == 2 {
			if v, ok := f.Value[1].(string); ok {
				if x, err := strconv.ParseFloat(v, 64); err == nil {
					active[alertID(f.Metric)] = x
				}
			}
		}
	}
	for _, a := range alerts {
		if at, ok := active[alertID(a.Metric)]; ok && historyAlerts[a.Metric["alertname"]] && int64(at) < since.Unix() {
			dropped = append(dropped, a.Metric["alertname"])
			continue
		}
		kept = append(kept, a)
	}
	return kept, dropped
}

// gate: what is not clean before an injection (nil = clean). before: the reset's sweep time.
func (r *runner) gate(ctx context.Context, before time.Time) []string {
	ps := r.dbProblems(ctx)
	if found, err := r.undeclared(ctx, before); err != nil {
		ps = append(ps, "objects: "+err.Error())
	} else {
		refs := make([]string, 0, len(found))
		for ref, why := range found {
			refs = append(refs, ref+" ("+why+")")
		}
		sort.Strings(refs)
		for _, ref := range refs {
			ps = append(ps, "leftover object "+ref)
		}
	}
	if !before.IsZero() {
		if n, err := r.oldEvents(ctx, before); err != nil {
			ps = append(ps, "events: "+err.Error())
		} else if n > 0 {
			ps = append(ps, fmt.Sprintf("%d events from before the reset", n))
		}
	}
	if a, err := r.alertsIn("firing|pending", before); err != nil {
		ps = append(ps, "alerts: "+err.Error())
	} else {
		for _, x := range a {
			ps = append(ps, "alert "+x)
		}
	}
	return append(ps, r.resourceProblems()...)
}

// oldEvents: events of the namespace recorded before t (the reset deletes them all once the room is quiet).
func (r *runner) oldEvents(ctx context.Context, t time.Time) (int, error) {
	out, err := r.outOnly(ctx, "", "kubectl", "-n", r.ns, "get", "events", "-o", "json")
	if err != nil {
		return 0, err
	}
	var list struct {
		Items []kobj `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return 0, err
	}
	n := 0
	for _, e := range list.Items {
		if e.Metadata.CreationTime.Before(t) {
			n++
		}
	}
	return n, nil
}

// onlyPending: every problem is an alert in state pending (nothing firing, nothing else unclean).
func onlyPending(ps []string) bool {
	if len(ps) == 0 {
		return false
	}
	for _, p := range ps {
		if !strings.HasPrefix(p, "alert ") || !strings.HasSuffix(p, " (pending)") {
			return false
		}
	}
	return true
}

// settle gives a gate that failed only on pending alerts up to gateSettle to clear before it counts (2026-12-09: the
// zoo's report CronJob makes a pod every minute; while its container is created for a second or two
// KubeContainerWaiting is pending, and a gate that happened to look then cost a whole reset, twice in a row = an
// invalid scenario, about 1 run in 70). A pending alert that is real stays pending or fires, and still fails the gate.
func (r *runner) settle(ctx context.Context, swept time.Time, ps []string) []string {
	for deadline := time.Now().Add(gateSettle); onlyPending(ps) && time.Now().Before(deadline); {
		log.Printf("gate: only pending alerts (%s), checking again", strings.Join(ps, "; "))
		select {
		case <-ctx.Done():
			return ps
		case <-time.After(gateSettlePoll):
		}
		ps = r.gate(ctx, swept)
	}
	return ps
}

var gateSettle, gateSettlePoll = 60 * time.Second, 15 * time.Second

// GateRecord: one reset + gate of a scenario (clean.json in its directory).
type GateRecord struct {
	Attempt  int       `json:"attempt"`
	At       time.Time `json:"at"`
	ResetErr string    `json:"reset_error,omitempty"`
	Problems []string  `json:"problems,omitempty"`
	// Skipped: no reset was done, the clean stamp of SkipFrom (stamp.go) held and the gate passed.
	Skipped  bool      `json:"skipped,omitempty"`
	SkipFrom time.Time `json:"skip_from,omitempty"`
	// SkipDenied: ZOO_RESET_SKIP was on and the stamp could not be used; why (the reset then ran in full).
	SkipDenied string `json:"skip_denied,omitempty"`
	// Phases: seconds spent in each part of the reset and the gate (phases.go).
	Phases []phaseSec `json:"phases,omitempty"`
	// Residue: the leased cleanup deletes of earlier scenarios this reset ran first (residue.go).
	Residue []string `json:"residue,omitempty"`
}

// resetClean: reset and gate, a second reset when the first did not leave the room clean. The error says why the
// scenario cannot run; the records go to <dir>/clean.json (dir "" = not written).
func (r *runner) resetClean(ctx context.Context, dir string) error {
	var recs []GateRecord
	defer func() {
		if dir != "" {
			_ = writeJSON(filepath.Join(dir, "clean.json"), recs)
		}
	}()
	if ps := r.waitResources(ctx); len(ps) > 0 {
		recs = append(recs, GateRecord{At: time.Now().UTC(), Problems: ps})
		return fmt.Errorf("host: %s", strings.Join(ps, ", "))
	}
	denied := ""
	if skipEnabled() {
		residueMu.Lock()
		pending := r.pendingLeases()
		residueMu.Unlock()
		if len(pending) > 0 { // a cleanup did not finish: sweep it and check the cluster in full
			denied = "the cleanup of an earlier scenario did not finish (lease " + strings.Join(pending, ", ") + ")"
		} else if st, why := r.skipCheck(ctx); why == "" {
			if ps := r.settle(ctx, st.Swept, r.gate(ctx, st.Swept)); len(ps) > 0 {
				denied = "gate: " + strings.Join(ps, "; ")
			} else if err := r.commitBaseline(ctx); err != nil {
				// the skipped reset marks the baseline too (gen2knobs.go): without it the previous scenario's commits
				// on this lane stay inside the recent-change lookback of the next one (2026-12-17, lane residue)
				denied = "baseline commit: " + err.Error()
			} else {
				recs = append(recs, GateRecord{Attempt: 0, At: time.Now().UTC(), Skipped: true, SkipFrom: st.At})
				log.Printf("gate: clean (reset skipped: stamp of %s holds, pods, gitops and overlay unchanged)", st.At.Local().Format("15:04:05"))
				return nil
			}
		} else {
			denied = why
		}
		log.Printf("reset skip denied: %s", denied)
	}
	var last []string
	for attempt := 1; attempt <= 2; attempt++ {
		rec := GateRecord{Attempt: attempt}
		if attempt == 1 {
			rec.SkipDenied = denied
		}
		t0 := time.Now()
		rec.Residue = r.sweepLeases(ctx) // before the reset: what a scenario's cleanup left is gone before the gate looks
		swept, err := r.resetAt(ctx)
		rec.At = time.Now().UTC()
		rec.Phases = r.lastPhases
		if err != nil {
			rec.ResetErr = err.Error()
			last = []string{"reset: " + err.Error()}
		} else {
			tg := time.Now()
			last = r.settle(ctx, swept, r.gate(ctx, swept))
			rec.Phases = append(rec.Phases, phaseSec{"gate", time.Since(tg).Seconds()})
			if len(last) == 0 && integrityOn() { // 2026-12-12: what is outside the lane's namespace (integrity.go)
				ti := time.Now()
				last = r.integrityProblems(ctx)
				rec.Phases = append(rec.Phases, phaseSec{"integrity", time.Since(ti).Seconds()})
			}
		}
		log.Printf("reset phases (total %.0fs): %s", time.Since(t0).Seconds(), phasesString(rec.Phases))
		if err == nil && len(last) == 0 {
			recs = append(recs, rec)
			log.Printf("gate: clean (attempt %d)", attempt)
			r.writeStamp(ctx, swept)
			return nil
		}
		rec.Problems = last
		recs = append(recs, rec)
		log.Printf("gate: not clean (attempt %d): %s", attempt, strings.Join(last, "; "))
	}
	return fmt.Errorf("not clean after 2 resets: %s", strings.Join(last, "; "))
}

// deleteEvents: every event of the namespace, in one request (the API's delete-collection). `kubectl delete events
// --all` deletes them one by one and took 73 s for 373 events (2026-12-11, measured: the collection delete took 0.3 s
// and left none). Falls back to the one-by-one way when the collection delete fails.
func (r *runner) deleteEvents(ctx context.Context) {
	err := func() error {
		_, err := r.kubectl(ctx, "delete", "--raw", "/api/v1/namespaces/"+r.ns+"/events")
		return err
	}()
	if err == nil {
		return
	}
	log.Printf("reset: events: collection delete: %v (deleting one by one)", err)
	if _, err := r.kubectl(ctx, "-n", r.ns, "delete", "events", "--all"); err != nil {
		log.Printf("reset: %v", err)
	}
}
