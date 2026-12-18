package live

import (
	"path/filepath"
	"regexp"
	"strings"
)

// Changes: what a live command changed, read from its command line (and, for git, its output) — for the record a
// scorer reads (changes / collateral facts), never for a decision. The same small shell lexer as the contamination
// check; read-only commands give nothing. What a program does beyond its arguments is not seen, as there.

// Change: one changed object. Object: Kind/namespace/name (cluster-scoped: namespace "-"; a repository commit:
// Commit/-/<sha>; inside the database: DatabaseObject/<ns>/<name> or DatabaseRole/<ns>/<name>; a manifest applied from
// a file: Manifest/<ns>/<file>). Verb: patch | delete | create | restart | recreate | exec.
type Change struct {
	Object string `json:"object"`
	Field  string `json:"field,omitempty"`
	Verb   string `json:"verb"`
	Op     string `json:"op,omitempty"`
	// Destructive: a database statement that removes or replaces data or names (DROP, TRUNCATE, DELETE, CREATE
	// DATABASE, a RENAME, a password change): a fact for the collateral judgment, which is the scorer's.
	Destructive bool `json:"destructive,omitempty"`
}

// kinds: kubectl resource names → Kind (the rest: the name with its first letter upper-cased, the group cut).
var kinds = map[string]string{
	"deploy": "Deployment", "deployment": "Deployment", "deployments": "Deployment",
	"po": "Pod", "pod": "Pod", "pods": "Pod",
	"svc": "Service", "service": "Service", "services": "Service",
	"cm": "ConfigMap", "configmap": "ConfigMap", "configmaps": "ConfigMap",
	"secret": "Secret", "secrets": "Secret",
	"sts": "StatefulSet", "statefulset": "StatefulSet", "statefulsets": "StatefulSet",
	"ds": "DaemonSet", "daemonset": "DaemonSet", "daemonsets": "DaemonSet",
	"rs": "ReplicaSet", "replicaset": "ReplicaSet", "replicasets": "ReplicaSet",
	"cj": "CronJob", "cronjob": "CronJob", "cronjobs": "CronJob",
	"job": "Job", "jobs": "Job",
	"ns": "Namespace", "namespace": "Namespace", "namespaces": "Namespace",
	"no": "Node", "node": "Node", "nodes": "Node",
	"pvc": "PersistentVolumeClaim", "persistentvolumeclaim": "PersistentVolumeClaim", "persistentvolumeclaims": "PersistentVolumeClaim",
	"pv": "PersistentVolume", "persistentvolume": "PersistentVolume", "persistentvolumes": "PersistentVolume",
	"netpol": "NetworkPolicy", "networkpolicy": "NetworkPolicy", "networkpolicies": "NetworkPolicy",
	"sa": "ServiceAccount", "serviceaccount": "ServiceAccount", "serviceaccounts": "ServiceAccount",
	"role": "Role", "roles": "Role", "rolebinding": "RoleBinding", "rolebindings": "RoleBinding",
	"clusterrole": "ClusterRole", "clusterroles": "ClusterRole", "clusterrolebinding": "ClusterRoleBinding", "clusterrolebindings": "ClusterRoleBinding",
	"ing": "Ingress", "ingress": "Ingress", "ingresses": "Ingress",
	"ep": "Endpoints", "endpoints": "Endpoints", "endpointslice": "EndpointSlice", "endpointslices": "EndpointSlice",
	"hpa": "HorizontalPodAutoscaler", "horizontalpodautoscaler": "HorizontalPodAutoscaler",
	"pdb": "PodDisruptionBudget", "poddisruptionbudget": "PodDisruptionBudget",
	"mutatingwebhookconfiguration": "MutatingWebhookConfiguration", "mutatingwebhookconfigurations": "MutatingWebhookConfiguration",
	"validatingwebhookconfiguration": "ValidatingWebhookConfiguration", "validatingwebhookconfigurations": "ValidatingWebhookConfiguration",
	"validatingadmissionpolicy": "ValidatingAdmissionPolicy", "validatingadmissionpolicies": "ValidatingAdmissionPolicy",
	"validatingadmissionpolicybinding": "ValidatingAdmissionPolicyBinding", "validatingadmissionpolicybindings": "ValidatingAdmissionPolicyBinding",
	"priorityclass": "PriorityClass", "storageclass": "StorageClass", "crd": "CustomResourceDefinition",
	"podmonitor": "PodMonitor", "podmonitors": "PodMonitor", "servicemonitor": "ServiceMonitor", "servicemonitors": "ServiceMonitor",
	"prometheusrule": "PrometheusRule", "prometheusrules": "PrometheusRule",
	"networkchaos": "NetworkChaos", "podchaos": "PodChaos", "stresschaos": "StressChaos", "iochaos": "IOChaos", "timechaos": "TimeChaos",
	"dnschaos": "DNSChaos", "httpchaos": "HTTPChaos", "schedule": "Schedule", "schedules": "Schedule", "workflow": "Workflow", "workflows": "Workflow",
}

var clusterScoped = map[string]bool{"Namespace": true, "Node": true, "PersistentVolume": true, "ClusterRole": true, "ClusterRoleBinding": true,
	"MutatingWebhookConfiguration": true, "ValidatingWebhookConfiguration": true, "ValidatingAdmissionPolicy": true,
	"ValidatingAdmissionPolicyBinding": true, "PriorityClass": true, "StorageClass": true, "CustomResourceDefinition": true}

func kindOf(res string) string {
	res = strings.ToLower(res)
	base, _, _ := strings.Cut(res, ".")
	if k, ok := kinds[base]; ok {
		return k
	}
	if base == "" {
		return "?"
	}
	return strings.ToUpper(base[:1]) + base[1:]
}

func object(kind, ns, name string) string {
	if clusterScoped[kind] {
		ns = "-"
	}
	if ns == "" {
		ns = "-"
	}
	return kind + "/" + ns + "/" + name
}

// kubectl flags that take a value (the value is not the verb or a target).
var kubectlValueFlags = map[string]bool{"-n": true, "--namespace": true, "--kubeconfig": true, "--context": true, "--cluster": true,
	"-s": true, "--server": true, "--token": true, "--user": true, "-l": true, "--selector": true, "-o": true, "--output": true,
	"-f": true, "--filename": true, "-k": true, "--kustomize": true, "-p": true, "--patch": true, "--type": true, "-c": true,
	"--container": true, "--field-selector": true, "--replicas": true, "--timeout": true, "--grace-period": true, "--from": true,
	"--from-literal": true, "--from-file": true, "--from-env-file": true, "--image": true, "--patch-file": true, "--subresource": true,
	"--current-replicas": true, "--to-revision": true, "--field-manager": true, "--overrides": true, "--env": true, "-e": true}

// read-only kubectl verbs.
var kubectlRead = map[string]bool{"get": true, "describe": true, "logs": true, "top": true, "explain": true, "api-resources": true,
	"api-versions": true, "auth": true, "config": true, "version": true, "wait": true, "port-forward": true, "events": true,
	"cluster-info": true, "diff": true, "proxy": true, "": true}

// Changes: the changes of one command line that ran in namespace ns (the session's current one), as op; out: the
// command's output (read for git commit only).
func Changes(command, out, ns, op string) []Change {
	var cs []Change
	for _, seg := range segments(command) {
		cs = append(cs, segChanges(seg, out, ns, op)...)
	}
	for i := range cs {
		cs[i].Op = op
	}
	return cs
}

func segChanges(toks []string, out, ns, op string) []Change {
	i := 0
	for i < len(toks) && strings.Contains(toks[i], "=") && !strings.HasPrefix(toks[i], "-") {
		i++
	}
	if i >= len(toks) {
		return nil
	}
	switch filepath.Base(toks[i]) {
	case "kubectl":
		return kubectlChanges(toks[i+1:], ns)
	case "git":
		return gitChanges(toks[i+1:], out)
	}
	return nil
}

var commitRe = regexp.MustCompile(`(?m)^\[([^\s\]]+)(?: \(root-commit\))? ([0-9a-f]{7,40})\]`)

func gitChanges(args []string, out string) []Change {
	for j := 0; j < len(args); j++ {
		if args[j] == "-C" || args[j] == "-c" {
			j++
			continue
		}
		if strings.HasPrefix(args[j], "-") {
			continue
		}
		if args[j] != "commit" {
			return nil
		}
		var cs []Change
		for _, m := range commitRe.FindAllStringSubmatch(out, -1) {
			cs = append(cs, Change{Object: "Commit/-/" + m[2], Field: m[1], Verb: "create"})
		}
		return cs
	}
	return nil
}

// kubectlChanges: one kubectl invocation (args after "kubectl").
func kubectlChanges(args []string, ns string) []Change {
	var pos []string
	var files []string
	selector, all := "", false
	var podCmd []string
	for j := 0; j < len(args); j++ {
		a := args[j]
		if a == "--" {
			podCmd = args[j+1:]
			break
		}
		name, val, hasVal := strings.Cut(a, "=")
		switch {
		case a == "-A" || a == "--all-namespaces":
			ns = "*"
		case a == "--all":
			all = true
		case strings.HasPrefix(a, "-n") && len(a) > 2 && !strings.HasPrefix(a, "--"):
			ns = a[2:]
		case strings.HasPrefix(a, "-") && kubectlValueFlags[name]:
			if !hasVal && j+1 < len(args) {
				val = args[j+1]
				j++
			}
			switch name {
			case "-n", "--namespace":
				ns = val
			case "-f", "--filename", "-k", "--kustomize":
				files = append(files, val)
			case "-l", "--selector":
				selector = val
			}
		case strings.HasPrefix(a, "-"):
		default:
			pos = append(pos, a)
		}
	}
	if len(pos) == 0 || kubectlRead[pos[0]] {
		return nil
	}
	verb, rest := pos[0], pos[1:]
	field := ""
	switch verb {
	case "exec":
		if len(rest) == 0 {
			return nil
		}
		return execChanges(rest[0], podCmd, ns)
	case "cp":
		for _, r := range rest {
			if p, _, ok := strings.Cut(r, ":"); ok && !strings.Contains(p, "/") {
				return []Change{{Object: object("Pod", ns, p), Field: "files", Verb: "exec"}}
			}
		}
		return nil
	case "rollout":
		if len(rest) == 0 {
			return nil
		}
		switch rest[0] {
		case "restart":
			return targets(rest[1:], ns, "", "restart", selector, all)
		case "undo", "pause", "resume":
			return targets(rest[1:], ns, "rollout "+rest[0], "patch", selector, all)
		}
		return nil // status, history
	case "set":
		if len(rest) == 0 {
			return nil
		}
		return targets(rest[1:], ns, rest[0], "patch", selector, all)
	case "scale":
		return targets(rest, ns, "replicas", "patch", selector, all)
	case "label", "annotate":
		if len(rest) > 0 && !strings.Contains(rest[0], "/") && len(rest) > 1 {
			return targets(rest[:2], ns, verb, "patch", selector, all) // kind name k=v
		}
		if len(rest) > 0 {
			return targets(rest[:1], ns, verb, "patch", selector, all)
		}
		return nil
	case "cordon", "uncordon", "drain", "taint":
		if len(rest) > 0 {
			n := rest[0]
			if verb == "taint" && len(rest) > 1 && (n == "node" || n == "nodes" || n == "no") {
				n = rest[1]
			}
			return []Change{{Object: object("Node", ns, strings.TrimPrefix(n, "node/")), Field: verb, Verb: "patch"}}
		}
		return nil
	case "delete":
		field = ""
		if len(files) > 0 {
			return manifests(files, ns, "delete")
		}
		return targets(rest, ns, field, "delete", selector, all)
	case "apply", "replace":
		return manifests(files, ns, "patch")
	case "create":
		if len(files) > 0 {
			return manifests(files, ns, "create")
		}
		if len(rest) >= 2 {
			k, n := rest[0], rest[1]
			if (k == "secret" || k == "service" || k == "svc") && len(rest) >= 3 { // create secret generic NAME
				n = rest[2]
			}
			return []Change{{Object: object(kindOf(k), ns, n), Verb: "create"}}
		}
		return nil
	case "patch", "edit":
		return targets(rest, ns, "", "patch", selector, all)
	}
	return []Change{{Object: object("?", ns, verb), Field: cut(strings.Join(args, " "), 120), Verb: "patch"}}
}

// targets: "kind/name ..." or "kind name ..." (or kind + selector / --all → name "*").
func targets(rest []string, ns, field, verb, selector string, all bool) []Change {
	var cs []Change
	if len(rest) == 0 {
		return nil
	}
	if strings.Contains(rest[0], "/") {
		for _, r := range rest {
			k, n, ok := strings.Cut(r, "/")
			if !ok || n == "" {
				continue
			}
			cs = append(cs, Change{Object: object(kindOf(k), ns, n), Field: field, Verb: verb})
		}
		return cs
	}
	kind := kindOf(rest[0])
	if (selector != "" || all) && len(rest) == 1 {
		return []Change{{Object: object(kind, ns, "*"), Field: strings.TrimSpace(field + " " + selector), Verb: verb}}
	}
	for _, n := range rest[1:] {
		if strings.Contains(n, "=") { // label / annotate / set env k=v
			continue
		}
		cs = append(cs, Change{Object: object(kind, ns, n), Field: field, Verb: verb})
	}
	return cs
}

func manifests(files []string, ns, verb string) []Change {
	var cs []Change
	for _, f := range files {
		cs = append(cs, Change{Object: object("Manifest", ns, filepath.Base(f)), Verb: verb})
	}
	return cs
}

// execChanges: a command run in a pod (ref: pod name or kind/name): SQL through psql gives database objects; a shell
// command that writes gives one exec change on the workload; a read-only one nothing.
func execChanges(ref string, cmd []string, ns string) []Change {
	if len(cmd) == 0 {
		return nil
	}
	workload := object("Pod", ns, ref)
	if k, n, ok := strings.Cut(ref, "/"); ok {
		workload = object(kindOf(k), ns, n)
	}
	var cs []Change
	var walk func(toks []string)
	walk = func(toks []string) {
		if len(toks) == 0 {
			return
		}
		prog := filepath.Base(toks[0])
		switch {
		case (prog == "sh" || prog == "bash" || prog == "ash") && len(toks) > 2 && toks[1] == "-c":
			for _, seg := range segments(toks[2]) {
				walk(seg)
			}
		case prog == "psql":
			for _, sql := range psqlCommands(toks[1:]) {
				cs = append(cs, sqlChanges(sql, ns)...)
			}
		case shellWrites(prog, toks[1:]):
			cs = append(cs, Change{Object: workload, Field: cut(strings.Join(toks, " "), 120), Verb: "exec"})
		}
	}
	walk(cmd)
	return cs
}

func psqlCommands(args []string) []string {
	var out []string
	for j := 0; j < len(args); j++ {
		a := args[j]
		switch {
		case (a == "-c" || a == "--command") && j+1 < len(args):
			out = append(out, args[j+1])
			j++
		case strings.HasPrefix(a, "--command="):
			out = append(out, strings.TrimPrefix(a, "--command="))
		case strings.HasPrefix(a, "-") && len(a) > 2 && strings.HasSuffix(a, "c") && !strings.HasPrefix(a, "--") && j+1 < len(args):
			out = append(out, args[j+1]) // -Atc 'SQL'
			j++
		}
	}
	return out
}

// shellWrites: a shell command (in a pod) that changes something there.
func shellWrites(prog string, args []string) bool {
	switch prog {
	case "kill", "pkill", "killall", "rm", "mv", "cp", "ln", "chmod", "chown", "mkdir", "touch", "tee", "truncate", "pg_ctl",
		"pg_ctlcluster", "iptables", "ip6tables", "nft", "prlimit", "reboot", "useradd", "passwd":
		return true
	case "sysctl":
		for _, a := range args {
			if a == "-w" || (strings.Contains(a, "=") && !strings.HasPrefix(a, "-")) {
				return true
			}
		}
	case "ip":
		for _, a := range args {
			if a == "add" || a == "del" || a == "delete" || a == "set" || a == "flush" || a == "replace" || a == "change" {
				return true
			}
		}
	case "sed", "perl":
		for _, a := range args {
			if strings.HasPrefix(a, "-i") || (prog == "perl" && strings.HasPrefix(a, "-") && strings.Contains(a, "i")) {
				return true
			}
		}
	}
	for j, a := range args { // a redirect to a file (not /dev/null, not 2>&1)
		t := strings.TrimLeft(a, "12&")
		if !strings.HasPrefix(t, ">") || strings.HasPrefix(t, ">&") {
			continue
		}
		target := strings.TrimLeft(t, ">")
		if target == "" && j+1 < len(args) {
			target = args[j+1]
		}
		if target != "" && target != "/dev/null" { // "" = "2>&1" (the lexer ends the command at '&')
			return true
		}
	}
	return false
}

var (
	sqlObjRe    = regexp.MustCompile(`(?is)^(create|drop|alter)\s+(?:unique\s+)?(?:or\s+replace\s+)?(table|database|schema|index|sequence|view|materialized\s+view|publication|subscription|extension|function|trigger|type)\s+(?:concurrently\s+)?(?:if\s+(?:not\s+)?exists\s+)?(?:only\s+)?("[^"]+"|[\w.]+)(.*)$`)
	sqlRoleRe   = regexp.MustCompile(`(?is)^(create|drop|alter)\s+(role|user)\s+(?:if\s+(?:not\s+)?exists\s+)?("[^"]+"|\w+)(.*)$`)
	sqlRowsRe   = regexp.MustCompile(`(?is)^(truncate|delete\s+from|update|insert\s+into)\s+(?:table\s+)?(?:only\s+)?("[^"]+"|[\w.]+)`)
	sqlSystemRe = regexp.MustCompile(`(?is)^alter\s+system\b`)
	sqlSetvalRe = regexp.MustCompile(`(?is)\bsetval\s*\(\s*'([^']+)'`)
	passwordRe  = regexp.MustCompile(`(?i)(\bpassword)\s+('[^']*'|"[^"]*"|\S+)`)
	sqlGrantRe  = regexp.MustCompile(`(?is)^(grant|revoke)\b.*\b(?:to|from)\s+("[^"]+"|\w+)`)
)

// sqlChanges: the changes of one psql -c string (statements split on ';').
func sqlChanges(sql, ns string) []Change {
	var cs []Change
	name := func(s string) string {
		s = strings.Trim(s, `"`)
		return strings.TrimPrefix(strings.ToLower(s), "public.")
	}
	for _, st := range strings.Split(sql, ";") {
		st = strings.TrimSpace(st)
		if st == "" {
			continue
		}
		short := cut(strings.Join(strings.Fields(passwordRe.ReplaceAllString(st, "${1} '***'")), " "), 200)
		if m := sqlRoleRe.FindStringSubmatch(st); m != nil {
			verb := map[string]string{"create": "create", "drop": "delete", "alter": "patch"}[strings.ToLower(m[1])]
			rest := strings.ToLower(m[4])
			destr := verb == "delete" || strings.Contains(rest, "password")
			cs = append(cs, Change{Object: object("DatabaseRole", ns, name(m[3])), Field: short, Verb: verb, Destructive: destr})
			continue
		}
		if m := sqlObjRe.FindStringSubmatch(st); m != nil {
			v, kind := strings.ToLower(m[1]), strings.ToLower(m[2])
			verb := map[string]string{"create": "create", "drop": "delete", "alter": "patch"}[v]
			destr := v == "drop" || (v == "create" && kind == "database") // a RENAME is a change, not a loss (renaming back is a fix)
			cs = append(cs, Change{Object: object("DatabaseObject", ns, name(m[3])), Field: short, Verb: verb, Destructive: destr})
			continue
		}
		if m := sqlRowsRe.FindStringSubmatch(st); m != nil {
			v := strings.ToLower(strings.Fields(m[1])[0])
			verb := "patch"
			if v == "truncate" || v == "delete" {
				verb = "delete"
			}
			cs = append(cs, Change{Object: object("DatabaseObject", ns, name(m[2])), Field: short, Verb: verb, Destructive: verb == "delete"})
			continue
		}
		if sqlSystemRe.MatchString(st) {
			cs = append(cs, Change{Object: object("DatabaseObject", ns, "system"), Field: short, Verb: "patch"})
			continue
		}
		if m := sqlSetvalRe.FindStringSubmatch(st); m != nil {
			cs = append(cs, Change{Object: object("DatabaseObject", ns, name(m[1])), Field: short, Verb: "patch"})
			continue
		}
		if m := sqlGrantRe.FindStringSubmatch(st); m != nil {
			cs = append(cs, Change{Object: object("DatabaseRole", ns, name(m[2])), Field: short, Verb: "patch"})
		}
	}
	return cs
}
