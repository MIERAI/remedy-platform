package regress

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// Redacted replaces every secret value.
const Redacted = "REDACTED"

const secretWords = `PASSWORD|PASSWD|SECRET|TOKEN|API_?KEY|ACCESS_?KEY|PRIVATE_?KEY|CREDENTIAL|AUTH_?KEY`

var (
	pemRe = regexp.MustCompile(`-----BEGIN ([A-Z ]*)PRIVATE KEY-----[\s\S]*?-----END ([A-Z ]*)PRIVATE KEY-----`)
	// scheme://user:password@host
	urlCredRe = regexp.MustCompile(`(://[^:/@\s"'{}]+:)[^@\s"'{}]+@`)
	// env literal, flow style: { name: DB_PASSWORD, value: x }
	envFlowRe = regexp.MustCompile(`(?i)(name:\s*["']?[A-Z0-9_]*(?:` + secretWords + `)[A-Z0-9_]*["']?\s*,\s*value:\s*)("[^"]*"|'[^']*'|[^,}\s]+)`)
	// env literal, block style: name: DB_PASSWORD \n value: x
	envBlockRe = regexp.MustCompile(`(?im)(name:\s*["']?[A-Z0-9_]*(?:` + secretWords + `)[A-Z0-9_]*["']?[ \t]*\n[ \t]*value:[ \t]*)([^\s{\[(].*)$`)
	// a key that names a secret with a scalar value (YAML / text): password: x, API_TOKEN=x
	keyValRe = regexp.MustCompile(`(?im)^([ \t-]*["']?[A-Za-z0-9_.-]*(?:` + secretWords + `)[A-Za-z0-9_.-]*["']?[ \t]*[:=][ \t]*)([^\s{\[(&*|>].*)$`)
	tokenRes = []*regexp.Regexp{
		regexp.MustCompile(`ghp_[A-Za-z0-9]{20,}`),
		regexp.MustCompile(`github_pat_[A-Za-z0-9_]{20,}`),
		regexp.MustCompile(`xox[abposr]-[A-Za-z0-9-]{10,}`),
		regexp.MustCompile(`AKIA[0-9A-Z]{16}`),
		regexp.MustCompile(`sk-ant-[A-Za-z0-9_-]{20,}`),
		regexp.MustCompile(`sk-[A-Za-z0-9]{32,}`),
		regexp.MustCompile(`AIza[0-9A-Za-z_-]{35}`),
		regexp.MustCompile(`eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`),
		regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._~+/-]{20,}=*`),
	}
	secretKindRe = regexp.MustCompile(`(?m)^kind:\s*["']?Secret["']?\s*$`)
	dataKeyRe    = regexp.MustCompile(`^(\s*)(data|stringData):\s*(.*)$`)
	dataLineRe   = regexp.MustCompile(`^(\s*[^:\s#][^:]*:\s*)(\S.*)$`)
)

// RedactText hides secret values in one text (idempotent: RedactText(RedactText(s)) == RedactText(s)).
func RedactText(s string) string {
	if s == "" {
		return s
	}
	s = pemRe.ReplaceAllString(s, "-----BEGIN ${1}PRIVATE KEY-----"+Redacted+"-----END ${2}PRIVATE KEY-----")
	s = urlCredRe.ReplaceAllString(s, "${1}"+Redacted+"@")
	s = envFlowRe.ReplaceAllString(s, "${1}"+Redacted)
	s = envBlockRe.ReplaceAllString(s, "${1}"+Redacted)
	s = keyValRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := keyValRe.FindStringSubmatch(m)
		v := strings.TrimSpace(sub[2])
		if v == Redacted || strings.HasPrefix(v, "(") {
			return m // already hidden ("(literal, hidden)" in workload specs)
		}
		return sub[1] + Redacted
	})
	for _, re := range tokenRes {
		s = re.ReplaceAllString(s, Redacted)
	}
	return redactSecretManifests(s)
}

// redactSecretManifests: in every YAML document of kind Secret, the values under data / stringData.
func redactSecretManifests(s string) string {
	if !secretKindRe.MatchString(s) {
		return s
	}
	docs := strings.Split(s, "\n---")
	for i, d := range docs {
		if !secretKindRe.MatchString(d) {
			continue
		}
		lines := strings.Split(d, "\n")
		in, indent := false, 0
		for j, l := range lines {
			if m := dataKeyRe.FindStringSubmatch(l); m != nil {
				in, indent = true, len(m[1])
				if rest := strings.TrimSpace(m[3]); rest != "" && rest != "{}" {
					lines[j] = m[1] + m[2] + ": { redacted: " + Redacted + " }"
					in = false
				}
				continue
			}
			if !in {
				continue
			}
			if strings.TrimSpace(l) == "" {
				continue
			}
			if len(l)-len(strings.TrimLeft(l, " \t")) <= indent {
				in = false
				continue
			}
			if m := dataLineRe.FindStringSubmatch(l); m != nil && strings.TrimSpace(m[2]) != Redacted {
				lines[j] = m[1] + Redacted
			}
		}
		docs[i] = strings.Join(lines, "\n")
	}
	return strings.Join(docs, "\n---")
}

// Redact every text of a fixture in place.
func Redact(f *Fixture) {
	for k, v := range f.Gitops {
		f.Gitops[k] = RedactText(v)
	}
	for k, v := range f.Rendered {
		f.Rendered[k] = RedactText(v)
	}
	for i := range f.Incidents {
		in := &f.Incidents[i]
		in.Symptom.Summary = RedactText(in.Symptom.Summary)
		for k, v := range in.Symptom.Annotations {
			in.Symptom.Annotations[k] = RedactText(v)
		}
		for k, v := range in.Symptom.Labels {
			in.Symptom.Labels[k] = RedactText(v)
		}
		for k, r := range in.Recorded {
			r.Text = RedactText(r.Text)
			in.Recorded[k] = r
		}
		if in.Live != nil {
			in.Live.Reason = RedactText(in.Live.Reason)
		}
	}
	if f.Expect != nil {
		f.Expect.Note = RedactText(f.Expect.Note)
	}
	if f.Label != nil {
		f.Label.Note = RedactText(f.Label.Note)
	}
}

// Check: where a fixture still holds secret-looking content (nothing = clean). Only locations are returned,
// never the content itself.
func Check(f Fixture) []string {
	var out []string
	chk := func(where, s string) {
		if RedactText(s) != s {
			out = append(out, where)
		}
	}
	for k, v := range f.Gitops {
		chk("gitops "+k, v)
	}
	for k, v := range f.Rendered {
		chk("rendered "+k, v)
	}
	for _, in := range f.Incidents {
		chk(in.ID+" summary", in.Symptom.Summary)
		for k, v := range in.Symptom.Annotations {
			chk(fmt.Sprintf("%s annotation %s", in.ID, k), v)
		}
		for k, v := range in.Symptom.Labels {
			chk(fmt.Sprintf("%s label %s", in.ID, k), v)
		}
		for k, r := range in.Recorded {
			chk(fmt.Sprintf("%s recorded %s", in.ID, Truncate(k, 60)), r.Text)
		}
		if in.Live != nil {
			chk(in.ID+" live reason", in.Live.Reason)
		}
	}
	sort.Strings(out)
	return out
}
