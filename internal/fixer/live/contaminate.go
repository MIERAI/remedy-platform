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
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			if _, v, ok := strings.Cut(a, "="); ok {
				l.checkPath(v, add)
			}
			continue
		}
		l.checkPath(a, add)
	}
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
