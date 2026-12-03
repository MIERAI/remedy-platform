package learn

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/ledger"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// DirLedger: a plain directory in the data repo's layout (internal/ledger: outcomes/<yyyy>/<id>.json,
// cases/<category>/<id>.json), written directly without branches or PRs. It is what `remedy eval`
// exports: a snapshot standing for "these outcomes were reviewed and merged". The demo turns it into a
// git repo and from there everything goes through internal/ledger + a forge.
type DirLedger struct{ Dir string }

var _ port.Ledger = DirLedger{}

func writeJSON(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}

func (l DirLedger) RecordOutcome(_ context.Context, o contract.Outcome, c *contract.Case) (port.PR, error) {
	if err := writeJSON(filepath.Join(l.Dir, ledger.OutcomePath(o)), o); err != nil {
		return port.PR{}, err
	}
	if c != nil {
		cat := o.Category
		if cat == "" {
			cat = "uncategorized"
		}
		if err := writeJSON(filepath.Join(l.Dir, ledger.CasePath(cat, c.ID)), c); err != nil {
			return port.PR{}, err
		}
	}
	return port.PR{}, nil
}

// ReadOutcomes reads every outcome under dir/outcomes, most recent first.
func ReadOutcomes(dir string) ([]contract.Outcome, error) {
	var out []contract.Outcome
	err := walkJSON(filepath.Join(dir, "outcomes"), func(p string, b []byte) error {
		var o contract.Outcome
		if err := json.Unmarshal(b, &o); err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
		out = append(out, o)
		return nil
	})
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].At.Equal(out[j].At) {
			return out[i].At.After(out[j].At)
		}
		return out[i].Incident > out[j].Incident
	})
	return out, err
}

// ReadCases reads every case under dir/cases, by id.
func ReadCases(dir string) (map[string]*contract.Case, error) {
	out := map[string]*contract.Case{}
	err := walkJSON(filepath.Join(dir, "cases"), func(p string, b []byte) error {
		var c contract.Case
		if err := json.Unmarshal(b, &c); err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
		out[c.ID] = &c
		return nil
	})
	return out, err
}

func walkJSON(root string, fn func(path string, b []byte) error) error {
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(p, ".json") {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return fn(p, b)
	})
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func (l DirLedger) Outcomes(_ context.Context, category, by string, limit int) ([]contract.Outcome, error) {
	all, err := ReadOutcomes(l.Dir)
	if err != nil {
		return nil, err
	}
	var out []contract.Outcome
	for _, o := range all {
		if (category == "" || o.Category == category) && (by == "" || o.By == by) {
			out = append(out, o)
			if limit > 0 && len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}
