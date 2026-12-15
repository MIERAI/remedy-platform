package knowledge

import (
	"bytes"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/rule"
)

// WithEnvelope: a rule file of one document with its top-level `knowledge:` block replaced by env, or, without one,
// env inserted ahead of the first top-level key (after the leading comments). The body's lines are kept byte for byte;
// the result must parse as exactly one rule.
func WithEnvelope(raw []byte, env contract.KnowledgeEnvelope, file string) ([]byte, error) {
	var block bytes.Buffer
	enc := yaml.NewEncoder(&block)
	enc.SetIndent(2)
	if err := enc.Encode(map[string]contract.KnowledgeEnvelope{"knowledge": env}); err != nil {
		return nil, err
	}
	enc.Close()
	var out []string
	in, placed := false, false
	for _, line := range strings.SplitAfter(string(raw), "\n") {
		if line == "" {
			continue
		}
		switch {
		case strings.HasPrefix(line, "knowledge:"):
			in = true
			if !placed {
				out, placed = append(out, block.String()), true
			}
			continue
		case in && (strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t")):
			continue
		}
		in = false
		if !placed && line[0] != '#' && line[0] != ' ' && line[0] != '\n' && !strings.HasPrefix(line, "---") {
			out, placed = append(out, block.String()), true
		}
		out = append(out, line)
	}
	b := []byte(strings.Join(out, ""))
	rs, err := rule.Parse(b, file)
	if err != nil {
		return nil, err
	}
	if len(rs) != 1 {
		return nil, fmt.Errorf("%s: %d rule documents: a candidate file holds one rule", file, len(rs))
	}
	return b, nil
}
