package server

// Glue of the intake's dead letters (A5 intake design v0.1 §2.3, the intake part; switch dead_letter): the config →
// intake.DeadLetters, and the round's line of unmapped alert names. Not the kernel: the loop does not see it.

import (
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/intake"
)

// DeadLetterConfig: remedy.yaml `dead_letter:` (the block on = the switch on).
type DeadLetterConfig struct {
	// File: the dead-letter file (JSON lines; default <state>/dead-letters.jsonl).
	File string `yaml:"file,omitempty"`
}

func (c *Config) deadLetters() *intake.DeadLetters {
	if c.DeadLetter == nil {
		return nil
	}
	f := c.Path(c.DeadLetter.File)
	if f == "" {
		f = filepath.Join(c.State, "dead-letters.jsonl")
	}
	return &intake.DeadLetters{File: f}
}

// UnmappedLine: the round's unmapped alert names (most frequent first, at most 10) as one line for the operator; ""
// when there were none.
func UnmappedLine(top []intake.NameCount) string {
	if len(top) == 0 {
		return ""
	}
	total, names := roundNames(top)
	return i18n.T("intake.unmapped-top", total, names)
}

// UnseenLine: the round's alerts that fired and cleared between two scans, as one line; "" when there were none.
func UnseenLine(top []intake.NameCount) string {
	if len(top) == 0 {
		return ""
	}
	total, names := roundNames(top)
	return i18n.T("intake.unseen-top", total, names)
}

// roundNames: the total and "name×count, …".
func roundNames(top []intake.NameCount) (int, string) {
	parts := make([]string, len(top))
	total := 0
	for i, nc := range top {
		parts[i] = fmt.Sprintf("%s×%d", nc.Name, nc.Count)
		total += nc.Count
	}
	return total, strings.Join(parts, ", ")
}

// LogIntakeRound: the unmapped alert names and the alerts never seen by a scan since the last call, logged (nothing
// when off or none).
func (b *Built) LogIntakeRound(log *slog.Logger) {
	if b == nil || b.DeadLetters == nil {
		return
	}
	for _, line := range []string{UnmappedLine(b.DeadLetters.Round()), UnseenLine(b.DeadLetters.RoundUnseen())} {
		if line != "" {
			log.Info(line)
		}
	}
}
