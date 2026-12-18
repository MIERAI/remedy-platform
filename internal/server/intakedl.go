package server

// Glue of the dead letters (A5 intake design v0.1 §2.3): the intake part (switch dead_letter: the config →
// intake.DeadLetters, and the round's line of unmapped alert names; the loop does not see it) and the incidents' part
// (switch dead_letter.max_failures: the config → deadletter.Policy, the loop's Deps.DeadLetters). Not the kernel.

import (
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/deadletter"
	"github.com/MIERAI/remedy-platform/internal/i18n"
	"github.com/MIERAI/remedy-platform/internal/intake"
)

// DeadLetterConfig: remedy.yaml `dead_letter:` (the block on = the switch on).
type DeadLetterConfig struct {
	// File: the dead-letter file (JSON lines; default <state>/dead-letters.jsonl).
	File string `yaml:"file,omitempty"`
	// MaxFailures: an incident whose steps failed this often within Window is parked report-only for a human
	// (internal/deadletter; 0 = off: failures are retried every pass, as before).
	MaxFailures int `yaml:"max_failures,omitempty"`
	// Window: the failures counted (default 2h).
	Window Duration `yaml:"window,omitempty"`
}

func (c *Config) checkDeadLetter() error {
	if d := c.DeadLetter; d != nil && (d.MaxFailures < 0 || d.Window < 0 || (d.Window > 0 && d.MaxFailures == 0)) {
		return fmt.Errorf("dead_letter: max_failures ≥ 1 (and window ≥ 0) to park failing incidents")
	}
	return nil
}

// deadLetterPolicy: the incidents' dead letters (nil = off).
func (c *Config) deadLetterPolicy() *deadletter.Policy {
	if c.DeadLetter == nil || c.DeadLetter.MaxFailures <= 0 {
		return nil
	}
	return &deadletter.Policy{MaxFailures: c.DeadLetter.MaxFailures, Window: time.Duration(c.DeadLetter.Window)}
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

// LogIntakeRound: the unmapped alert names and the alerts never seen by a scan since the last call, and the storm's
// lines (intake.storm: one per storm going on, a summary per storm ended), logged (nothing when off or none).
func (b *Built) LogIntakeRound(log *slog.Logger) {
	if b == nil {
		return
	}
	lines := b.Storm.Lines() // storm.go: intake.storm (nil = none)
	if b.DeadLetters != nil {
		lines = append(lines, UnmappedLine(b.DeadLetters.Round()), UnseenLine(b.DeadLetters.RoundUnseen()))
	}
	for _, line := range lines {
		if line != "" {
			log.Info(line)
		}
	}
}
