package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
)

// Ref delivery. A job's ref is a commit of the controller's repository; a remote machine's checkout may not have it
// (2026-12-09: a ref pushed to a private remote only was missing on two machines and every batch failed until a bundle
// was copied by hand). Before a batch starts on a remote machine the controller checks the ref there and, when it is
// missing, ships a git bundle of it (the repository is small: the whole history is about a megabyte).

// refSource is the controller's repository: Config.RefSource, else the repo of the first machine without ssh.
func (c *Config) refSource() string {
	if c.RefSource != "" {
		return expandHome(c.RefSource)
	}
	for _, m := range c.Machines {
		if m.SSH == "" && m.Repo != "" {
			return expandHome(m.Repo)
		}
	}
	return ""
}

var shaRE = regexp.MustCompile(`^[0-9a-f]{7,40}$`)

func RefCheckScript(m *Machine, ref string) string {
	return exports(map[string]string{"ZQ_REPO": m.Repo, "ZQ_REF": ref}) +
		`R=$(x "$ZQ_REPO"); if git -C "$R" cat-file -e "$ZQ_REF^{commit}" 2>/dev/null; then echo ref=have; else echo ref=missing; fi` + "\n"
}

func RefShipScript(m *Machine, ref, bundleB64 string) string {
	return exports(map[string]string{"ZQ_REPO": m.Repo, "ZQ_REF": ref}) + `R=$(x "$ZQ_REPO"); T=$(mktemp)
base64 -d > "$T" <<'ZQ_EOF_BUNDLE'
` + bundleB64 + `
ZQ_EOF_BUNDLE
git -C "$R" fetch -q "$T" "refs/zq-ship/$ZQ_REF:refs/zq-ship/$ZQ_REF" && git -C "$R" cat-file -e "$ZQ_REF^{commit}" && echo ref=shipped
rm -f "$T"
`
}

// bundleRef makes a base64 (wrapped) git bundle of ref from the repository src, under refs/zq-ship/<ref>.
func bundleRef(ctx context.Context, src, ref string) (string, error) {
	if !shaRE.MatchString(ref) {
		return "", fmt.Errorf("ref %q is not a commit sha", ref)
	}
	name := "refs/zq-ship/" + ref
	git := func(args ...string) ([]byte, error) {
		return exec.CommandContext(ctx, "git", append([]string{"-C", src}, args...)...).Output()
	}
	if _, err := git("cat-file", "-e", ref+"^{commit}"); err != nil {
		return "", fmt.Errorf("ref %s not in %s", ref, src)
	}
	if _, err := git("update-ref", name, ref); err != nil {
		return "", err
	}
	defer git("update-ref", "-d", name) //nolint:errcheck // a leftover ship ref is harmless
	raw, err := git("bundle", "create", "-", name)
	if err != nil {
		return "", fmt.Errorf("git bundle: %v", err)
	}
	s := base64.StdEncoding.EncodeToString(raw)
	var w strings.Builder
	for len(s) > 76 {
		w.WriteString(s[:76] + "\n")
		s = s[76:]
	}
	w.WriteString(s)
	return w.String(), nil
}

// ensureRef makes sure a remote machine has the job's ref; true when it has it (or the job has no ref / the machine
// is the controller's own). Known-good (machine, ref) pairs are not checked again.
func (e *Engine) ensureRef(ctx context.Context, m *Machine, ref string) bool {
	if ref == "" || m.SSH == "" || e.refOK[m.Label+"@"+ref] {
		return true
	}
	out, err := e.tr.Run(ctx, m, RefCheckScript(m, ref))
	if err != nil {
		e.logf("ref %s on %s: check failed: %v", short(ref), m.Label, err)
		return false
	}
	if strings.Contains(out, "ref=have") {
		e.refOK[m.Label+"@"+ref] = true
		return true
	}
	src := e.cfg.refSource()
	if src == "" {
		e.logf("ref %s missing on %s and no ref_source to ship it from", short(ref), m.Label)
		return false
	}
	b, err := bundleRef(ctx, src, ref)
	if err != nil {
		e.logf("ref %s missing on %s, cannot bundle it: %v", short(ref), m.Label, err)
		return false
	}
	out, err = e.tr.Run(ctx, m, RefShipScript(m, ref, b))
	if err != nil || !strings.Contains(out, "ref=shipped") {
		e.logf("ref %s: shipping to %s failed: %v %s", short(ref), m.Label, err, strings.TrimSpace(out))
		return false
	}
	e.logf("ref %s shipped to %s (bundle, %d KB)", short(ref), m.Label, len(b)*3/4/1024)
	e.refOK[m.Label+"@"+ref] = true
	return true
}

func short(ref string) string {
	if len(ref) > 7 {
		return ref[:7]
	}
	return ref
}
