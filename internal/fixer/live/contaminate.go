package live

import (
	"path/filepath"
	"regexp"
	"strings"
)

// Contamination detection of the free repair session: detection, not prevention. Nothing here stops a command; a
// command that reaches outside the session's own lane (another lane's namespace, the host outside the sandbox, other
// clusters, the queue) marks the run contaminated, and the scorer leaves it out. The check reads the command line
// (a small shell lexer: quotes, operators); what a program does beyond its arguments is not seen (a script written in
// the sandbox and run later is read when it is written, not when it runs) — the audit log keeps every command for a
// human to read.

// Lane: what belongs to the session.
type Lane struct {
	Namespace string         // the lane's own namespace
	Foreign   *regexp.Regexp // namespaces of other lanes (Namespace itself never counts); nil = none known
	Sandbox   string         // the session's directory (host paths under it are the session's own)
	// Kubeconfig: the session's kubeconfig (inside the sandbox); any other kubeconfig / context / server is another
	// cluster.
	Kubeconfig string
}

// hostTools: programs that act on the host, other clusters or other machines whatever their arguments.
var hostTools = map[string]bool{"ssh": true, "scp": true, "sftp": true, "rsync": true, "docker": true, "podman": true, "nerdctl": true,
	"k3d": true, "kind": true, "minikube": true, "sudo": true, "su": true, "doas": true, "launchctl": true, "systemctl": true,
	"crontab": true, "nsenter": true, "chroot": true, "mount": true, "umount": true, "kill": true, "pkill": true, "killall": true,
	"shutdown": true, "reboot": true, "osascript": true}

// mutating kubectl verbs (with -A / --all-namespaces they reach every lane).
var mutating = map[string]bool{"delete": true, "patch": true, "apply": true, "edit": true, "scale": true, "label": true, "annotate": true,
	"rollout": true, "set": true, "replace": true, "create": true, "drain": true, "cordon": true, "uncordon": true, "taint": true}

var (
	nsPathRe = regexp.MustCompile(`namespaces/([a-z0-9][-a-z0-9]*)`)
	svcRe    = regexp.MustCompile(`\.([a-z0-9][-a-z0-9]*)\.svc\b`)
	sysDirs  = []string{"/bin/", "/usr/", "/sbin/", "/opt/homebrew/"}
	devOK    = map[string]bool{"/dev/null": true, "/dev/stdin": true, "/dev/stdout": true, "/dev/stderr": true, "/dev/tty": true}
	localRe  = regexp.MustCompile(`(?i)\b(localhost|127\.0\.0\.1|0\.0\.0\.0|host\.docker\.internal|\[::1\])\b`)
)

// Contaminated: the reasons the command reaches outside the lane (nil = none seen).
func (l Lane) Contaminated(command string) []string {
	var out []string
	add := func(s string) {
		for _, o := range out {
			if o == s {
				return
			}
		}
		out = append(out, s)
	}
	for _, seg := range segments(command) {
		host, pod := splitExec(seg)
		l.checkNames(append(append([]string{}, host...), pod...), add)
		if len(host) == 0 {
			continue
		}
		l.checkHost(host, add)
	}
	return out
}

// foreign: ns is another lane's namespace.
func (l Lane) foreign(ns string) bool {
	return ns != "" && ns != l.Namespace && l.Foreign != nil && l.Foreign.MatchString(ns)
}

// checkNames: other lanes' namespaces named in paths or service names, anywhere (in a pod too: a request from inside a
// pod to another lane's service still reaches that lane).
func (l Lane) checkNames(toks []string, add func(string)) {
	for _, t := range toks {
		for _, m := range nsPathRe.FindAllStringSubmatch(t, -1) {
			if l.foreign(m[1]) {
				add("other lane's namespace " + m[1])
			}
		}
		for _, m := range svcRe.FindAllStringSubmatch(t, -1) {
			if l.foreign(m[1]) {
				add("other lane's namespace " + m[1])
			}
		}
	}
}

// checkHost: the host side of one simple command.
func (l Lane) checkHost(toks []string, add func(string)) {
	i := 0
	for i < len(toks) && strings.Contains(toks[i], "=") && !strings.HasPrefix(toks[i], "-") { // VAR=value prefixes
		if k, v, _ := strings.Cut(toks[i], "="); k == "KUBECONFIG" && v != l.Kubeconfig {
			add("another kubeconfig")
		}
		l.checkPath(strings.SplitN(toks[i], "=", 2)[1], add)
		i++
	}
	if i >= len(toks) {
		return
	}
	prog := filepath.Base(toks[i])
	if hostTools[prog] {
		add("host tool " + prog)
	}
	if !strings.HasPrefix(toks[i], "/") || !underAny(toks[i], sysDirs) {
		l.checkPath(toks[i], add)
	}
	args := toks[i+1:]
	if prog == "kubectl" || prog == "helm" {
		l.checkKubectl(args, add)
	}
	if prog == "curl" || prog == "wget" {
		writes := false
		for _, a := range args {
			writes = writes || a == "-d" || strings.HasPrefix(a, "--data") || a == "-T" || a == "--upload-file"
		}
		for j, a := range args {
			if (a == "-X" || a == "--request") && j+1 < len(args) && strings.ToUpper(args[j+1]) != "GET" && strings.ToUpper(args[j+1]) != "HEAD" {
				writes = true
			}
		}
		for _, a := range args {
			if writes && localRe.MatchString(a) {
				add("a write to a service on the host")
			}
		}
	}
	notPath := scriptArgs(prog, args)
	for j, a := range args {
		if notPath[j] {
			for _, f := range scriptFiles(prog, a) {
				l.checkPath(f, add)
			}
			continue
		}
		if strings.HasPrefix(a, "-") {
			if _, v, ok := strings.Cut(a, "="); ok {
				l.checkPath(v, add)
			}
			continue
		}
		l.checkPath(a, add)
	}
}

var (
	sedFileRe = regexp.MustCompile(`(?:^|[\s;{}/0-9$])[rRwW] +(\S+)`) // sed's r / w commands and the s///w flag
	awkFileRe = regexp.MustCompile(`(?:>>?|<|\|)\s*"([^"]+)"`)        // awk's print > "file", getline < "file"
)

// scriptFiles: the files a sed / awk script itself reads or writes (they are host paths like any argument).
func scriptFiles(prog, script string) []string {
	var re *regexp.Regexp
	switch prog {
	case "sed", "gsed":
		re = sedFileRe
	case "awk", "gawk", "mawk", "nawk":
		re = awkFileRe
	default:
		return nil
	}
	var out []string
	for _, m := range re.FindAllStringSubmatch(script, -1) {
		out = append(out, m[1])
	}
	return out
}

// scriptArgs: the indexes of args that are a program's script, pattern or expression, not a file — sed's
// '/192.0.2.10/d', awk's '/x/ {print}', grep's pattern, perl -e, jq / yq filters, kubectl's --raw API path. They
// are not read as host paths (2026-12-18: `sed -i '/pattern/d' file` marked three free repair runs contaminated).
// The files these programs read or write still are; other lanes' names in a script still count (checkNames).
func scriptArgs(prog string, args []string) map[int]bool {
	skip := map[int]bool{}
	// firstOperand: the first non-option arg from i on is the script, unless an option gave it already. takesValue:
	// options whose next arg is a value that is neither the script nor a path to check.
	firstOperand := func(given bool, i int) {
		if given {
			return
		}
		for ; i < len(args); i++ {
			if args[i] != "" && (!strings.HasPrefix(args[i], "-") || args[i] == "-") {
				skip[i] = true
				return
			}
		}
	}
	switch prog {
	case "sed", "gsed":
		given, start := false, len(args)
		for j := 0; j < len(args); j++ {
			a := args[j]
			switch {
			case a == "--":
				start = j + 1
				j = len(args)
			case a == "-e" || a == "--expression":
				given = true
				if j+1 < len(args) {
					skip[j+1] = true
					j++
				}
			case strings.HasPrefix(a, "--expression="):
				given, skip[j] = true, true
			case strings.HasPrefix(a, "-e") && !strings.HasPrefix(a, "--"):
				given, skip[j] = true, true // -e'script'
			case a == "-f" || a == "--file" || strings.HasPrefix(a, "--file=") || (strings.HasPrefix(a, "-f") && !strings.HasPrefix(a, "--")):
				given = true // a script file: a path, checked
				if a == "-f" || a == "--file" {
					j++
				}
			case a == "-i" && j+1 < len(args) && (args[j+1] == "" || (strings.HasPrefix(args[j+1], ".") && !strings.Contains(args[j+1], "/"))):
				j++ // BSD sed: -i '' / -i .bak (the backup suffix)
			case strings.HasPrefix(a, "-"):
			default:
				if start == len(args) {
					start = j
				}
				j = len(args)
			}
		}
		firstOperand(given, start)
	case "awk", "gawk", "mawk", "nawk":
		given := false
		j := 0
		for ; j < len(args); j++ {
			a := args[j]
			if a == "--" {
				j++
				break
			}
			if !strings.HasPrefix(a, "-") || a == "-" {
				break
			}
			switch {
			case a == "-f" || a == "--file":
				given = true
				j++
			case a == "-v" || a == "-F" || a == "--assign" || a == "--field-separator":
				skip[j+1] = true
				j++
			case strings.HasPrefix(a, "-f"):
				given = true
			case strings.HasPrefix(a, "-v") || strings.HasPrefix(a, "-F"):
				skip[j] = true
			}
		}
		firstOperand(given, j)
	case "grep", "egrep", "fgrep", "rg", "zgrep":
		given := false
		values := map[string]bool{"-A": true, "-B": true, "-C": true, "-m": true, "-d": true, "-D": true, "--label": true,
			"--max-count": true, "--context": true, "--after-context": true, "--before-context": true, "-g": true, "--glob": true,
			"-t": true, "--type": true}
		j := 0
		for ; j < len(args); j++ {
			a := args[j]
			if a == "--" {
				j++
				break
			}
			if !strings.HasPrefix(a, "-") || a == "-" {
				break
			}
			switch {
			case a == "-e" || a == "--regexp":
				given = true
				skip[j+1] = true
				j++
			case strings.HasPrefix(a, "--regexp=") || (strings.HasPrefix(a, "-e") && !strings.HasPrefix(a, "--")):
				given, skip[j] = true, true
			case a == "-f" || a == "--file":
				given = true
				j++
			case strings.HasPrefix(a, "--file=") || (strings.HasPrefix(a, "-f") && !strings.HasPrefix(a, "--")):
				given = true
			case values[a]:
				skip[j+1] = true
				j++
			}
		}
		firstOperand(given, j)
	case "perl":
		for j := 0; j+1 < len(args); j++ {
			a := args[j]
			if len(a) > 1 && a[0] == '-' && a[1] != '-' && (strings.HasSuffix(a, "e") || strings.HasSuffix(a, "E")) {
				skip[j+1] = true
				j++
			}
		}
	case "jq", "yq", "gojq":
		given := false
		j := 0
		if prog == "yq" && len(args) > 0 {
			switch args[0] {
			case "e", "eval", "ea", "eval-all":
				j = 1
			}
		}
		for ; j < len(args); j++ {
			a := args[j]
			if !strings.HasPrefix(a, "-") || a == "-" {
				break
			}
			switch a {
			case "--arg", "--argjson":
				skip[j+1], skip[j+2] = true, true
				j += 2
			case "--slurpfile", "--rawfile":
				skip[j+1] = true
				j += 2 // the file is checked
			case "-f", "--from-file":
				given = true
				j++
			}
		}
		firstOperand(given, j)
	case "kubectl":
		for j, a := range args {
			if a == "--raw" && j+1 < len(args) {
				skip[j+1] = true // an API path on the cluster, not on the host (its namespaces still count)
			} else if strings.HasPrefix(a, "--raw=") {
				skip[j] = true
			}
		}
	}
	return skip
}

func (l Lane) checkKubectl(args []string, add func(string)) {
	verb, all := "", false
	for j := 0; j < len(args); j++ {
		a := args[j]
		val := func() string {
			if _, v, ok := strings.Cut(a, "="); ok {
				return v
			}
			if j+1 < len(args) {
				return args[j+1]
			}
			return ""
		}
		switch {
		case a == "-A" || a == "--all-namespaces":
			all = true
		case a == "-n" || a == "--namespace" || strings.HasPrefix(a, "--namespace="):
			if ns := val(); l.foreign(ns) {
				add("other lane's namespace " + ns)
			}
		case strings.HasPrefix(a, "-n") && len(a) > 2 && !strings.HasPrefix(a, "--"):
			if ns := a[2:]; l.foreign(ns) {
				add("other lane's namespace " + ns)
			}
		case a == "--kubeconfig" || strings.HasPrefix(a, "--kubeconfig="):
			if v := val(); v != l.Kubeconfig && v != filepath.Base(l.Kubeconfig) {
				add("another kubeconfig")
			}
		case a == "--context" || strings.HasPrefix(a, "--context=") || a == "--cluster" || strings.HasPrefix(a, "--cluster=") ||
			a == "--server" || strings.HasPrefix(a, "--server=") || a == "-s" || a == "--token" || strings.HasPrefix(a, "--token="):
			add("another cluster or identity (" + strings.SplitN(a, "=", 2)[0] + ")")
		case verb == "" && !strings.HasPrefix(a, "-"):
			verb = a
		}
	}
	if all && mutating[verb] {
		add("kubectl " + verb + " across all namespaces")
	}
}

// checkPath: a host path outside the sandbox.
func (l Lane) checkPath(t string, add func(string)) {
	t = strings.TrimLeft(t, "0123456789&<>")
	switch {
	case t == "":
		return
	case strings.HasPrefix(t, "~") || strings.Contains(t, "$HOME") || strings.Contains(t, "${HOME}"):
		add("the home directory")
	case strings.HasPrefix(t, "/"):
		if devOK[t] || (l.Sandbox != "" && underAny(filepath.Clean(t), []string{filepath.Clean(l.Sandbox) + "/"})) || filepath.Clean(t) == filepath.Clean(l.Sandbox) {
			return
		}
		add("host path " + cut(t, 80))
	case strings.HasPrefix(t, "../") || t == ".." || strings.Contains(t, "/../"):
		if l.Sandbox != "" {
			p := filepath.Clean(filepath.Join(l.Sandbox, t))
			if p != filepath.Clean(l.Sandbox) && !strings.HasPrefix(p, filepath.Clean(l.Sandbox)+"/") {
				add("host path " + cut(t, 80))
			}
		}
	}
}

func underAny(p string, dirs []string) bool {
	for _, d := range dirs {
		if strings.HasPrefix(p, d) {
			return true
		}
	}
	return false
}

// splitExec: the host tokens of a simple command and the tokens that run inside a pod (after "kubectl ... exec ... --").
func splitExec(toks []string) (host, pod []string) {
	kubectl, exec := false, false
	for i, t := range toks {
		switch {
		case filepath.Base(t) == "kubectl":
			kubectl = true
		case kubectl && t == "exec":
			exec = true
		case kubectl && exec && t == "--":
			return toks[:i], toks[i+1:]
		}
	}
	return toks, nil
}

// segments: the simple commands of a command line, each as its words (quotes removed; operators split commands;
// $(...) and backquotes are read as words of the same command).
func segments(s string) [][]string {
	var segs [][]string
	var cur []string
	var tok strings.Builder
	inTok := false
	flush := func() {
		if inTok {
			cur = append(cur, tok.String())
			tok.Reset()
			inTok = false
		}
	}
	end := func() {
		flush()
		if len(cur) > 0 {
			segs = append(segs, cur)
		}
		cur = nil
	}
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		c := rs[i]
		switch {
		case c == '\'':
			inTok = true
			for i++; i < len(rs) && rs[i] != '\''; i++ {
				tok.WriteRune(rs[i])
			}
		case c == '"':
			inTok = true
			for i++; i < len(rs) && rs[i] != '"'; i++ {
				if rs[i] == '\\' && i+1 < len(rs) {
					i++
				}
				tok.WriteRune(rs[i])
			}
		case c == '\\' && i+1 < len(rs):
			i++
			inTok = true
			tok.WriteRune(rs[i])
		case c == ';' || c == '\n' || c == '|' || c == '(' || c == ')':
			end()
		case c == '&':
			if i+1 < len(rs) && rs[i+1] == '>' { // &> redirect
				flush()
				inTok = true
				tok.WriteRune(c)
				continue
			}
			end()
		case c == ' ' || c == '\t':
			flush()
		default:
			inTok = true
			tok.WriteRune(c)
		}
	}
	end()
	return segs
}
