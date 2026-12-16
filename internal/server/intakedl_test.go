package server

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/intake"
)

// dead_letter: off without the block; on, the file defaults into the state directory; the round's line lists the names.
func TestDeadLetterConfig(t *testing.T) {
	c := &Config{State: "st"}
	if c.deadLetters() != nil {
		t.Fatal("dead letters on without the block")
	}
	c.DeadLetter = &DeadLetterConfig{}
	if dl := c.deadLetters(); dl == nil || dl.File != filepath.Join("st", "dead-letters.jsonl") {
		t.Fatalf("default file: %+v", dl)
	}
	on := false
	for _, s := range Switches {
		if s.Key == "dead_letter" {
			on = s.Status == SwitchUnverified && s.Expires == unverifiedUntil && s.On(c)
		}
	}
	if !on {
		t.Fatal("dead_letter is not registered as an unverified switch that this config turns on")
	}
	if UnmappedLine(nil) != "" {
		t.Fatal("a line for no unmapped alerts")
	}
	line := UnmappedLine([]intake.NameCount{{Name: "AppQueueSlow", Count: 3}, {Name: "DiskSlow", Count: 1}})
	if !strings.Contains(line, "4") || !strings.Contains(line, "AppQueueSlow×3, DiskSlow×1") {
		t.Fatalf("line %q", line)
	}
	if UnseenLine(nil) != "" || !strings.Contains(UnseenLine([]intake.NameCount{{Name: "KubePodCrashLooping", Count: 2}}), "KubePodCrashLooping×2") {
		t.Fatal("unseen line")
	}
}
