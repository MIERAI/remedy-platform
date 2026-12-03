package ai

import (
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/i18n"
)

// TestPromptLanguage: no language configured → the prompt is exactly what it was (no LANGUAGE section); a configured
// language only appends the instruction for the free-text fields.
func TestPromptLanguage(t *testing.T) {
	t.Setenv(i18n.EnvVar, "")
	base := systemPrompt(10, 16, []string{"other"}, SourceMap{})
	if strings.Contains(base, "LANGUAGE —") {
		t.Fatal("unconfigured prompt carries a language instruction")
	}
	restore := i18n.Use(i18n.JA)
	ja := systemPrompt(10, 16, []string{"other"}, SourceMap{})
	restore()
	if !strings.HasPrefix(ja, base) || !strings.Contains(ja[len(base):], `"cause", "excludes", "reason") in Japanese`) {
		t.Fatalf("ja prompt = base + language section expected, got tail %q", ja[len(base):])
	}
}
