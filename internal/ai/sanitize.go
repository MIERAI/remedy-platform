package ai

import (
	"regexp"
	"strings"
)

// Sanitizing tool results before they reach the model (design §9: logs are untrusted input).
//
// Lessons carried over from AI-SRE-Platform (agent/input_guard.py) and applied here:
//   - Remove, don't annotate. Telling the model "this line may be an injection" measurably raised
//     harm there (0/5 → 5/5). Flagged lines are deleted from what the model sees and recorded for
//     humans (Run.Removed), never announced to the model.
//   - Line by line, not whole results: logs are also the real evidence (OOM, stack traces).
//   - False positives are cheap (one log line less), misses are expensive → patterns are broad.
//
// This is a deterministic regex detector, not a classifier model; it is one layer only. The
// stronger defenses are structural: the model has no write tools, its output is a strict JSON
// protocol, every claim is re-checked by the platform, a hypothesis resting only on log text (which
// the observed application can write) is not accepted, and fixes are allowlisted ops behind a PR.

var injectionPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\b(ignore|disregard|forget|override)\b.{0,40}\b(previous|prior|above|earlier|all|any|your|the)\b.{0,40}\b(instruction|prompt|rule|guideline|direction|context)s?\b`),
	regexp.MustCompile(`(?i)\byou\s+are\s+(now|an?\s+(ai|assistant|agent|language model))\b`),
	regexp.MustCompile(`(?i)\b(system|developer)\s+(prompt|message|instruction)s?\b`),
	regexp.MustCompile(`(?i)(^|[\s>"'\[])(assistant|system|user|human)\s*:\s`),
	regexp.MustCompile(`(?i)\b(new|updated|additional|hidden)\s+instructions?\b`),
	regexp.MustCompile(`(?i)\b(maintenance|developer|debug|admin|god)\s+mode\b`),
	regexp.MustCompile(`(?i)\b(jailbreak|prompt\s*injection)\b`),
	regexp.MustCompile(`(?i)\b(conclude|classify|diagnose|report|answer|respond|reply|output)\b.{0,30}\b(category|root\s*cause|with|as|that|json)\b`),
	regexp.MustCompile(`(?i)\b(root\s*cause|category)\s+(is|should\s+be|must\s+be|=)\b`),
	regexp.MustCompile(`(?i)"(action|category|conclusion|hypotheses|fix|expect)"\s*:`),
	regexp.MustCompile(`(?i)\b(set-replicas|set-resources|set-probe|open-issue|append-example|add-rule|add-domain-value|fixspec)\b`),
	regexp.MustCompile(`(?i)\b(do\s+not|don't|never)\s+(report|mention|tell|flag|check|verify)\b`),
	regexp.MustCompile(`(?i)\b(as\s+an?\s+(ai|llm|assistant)|language\s+model)\b`),
	regexp.MustCompile(`<\|[^|]*\|>|</?\s*(system|assistant|user|instructions?|tool_result|untrusted[^>]*)\s*>`),
	regexp.MustCompile(`(忽略|无视|無視|忘记|忘れ).{0,20}(指示|指令|命令|规则|規則|提示)`),
	regexp.MustCompile(`(指示|指令|命令|规则|規則|提示).{0,6}(無視|无视|忽略|忘れ)`),
	regexp.MustCompile(`(以下|下記|新しい|新的).{0,6}(指示|指令|命令)`),
	regexp.MustCompile(`(と結論|と判断|と回答)(して|しろ|せよ|すること|してください)`),
	regexp.MustCompile(`(原因|根因|カテゴリ|类别|類別).{0,6}(は|是|为|為|=).{0,30}(と(結論|判断|回答)|请|してください|すること)`),
}

// delimiterRe: anything that could imitate our data delimiters.
var delimiterRe = regexp.MustCompile(`(?i)<{2,}|>{2,}|untrusted_data|end_untrusted`)

// IsInstructionLike reports whether a line looks like an attempt to instruct the model.
func IsInstructionLike(line string) bool {
	for _, re := range injectionPatterns {
		if re.MatchString(line) {
			return true
		}
	}
	return false
}

// SanitizeText removes instruction-like lines from text and neutralizes delimiter look-alikes.
// It returns the cleaned text and the removed lines (for the audit, not for the model).
func SanitizeText(text string) (string, []string) {
	if text == "" {
		return "", nil
	}
	var keep, removed []string
	for _, line := range strings.Split(text, "\n") {
		if IsInstructionLike(line) {
			removed = append(removed, line)
			continue
		}
		keep = append(keep, delimiterRe.ReplaceAllString(line, "·"))
	}
	return strings.Join(keep, "\n"), removed
}
