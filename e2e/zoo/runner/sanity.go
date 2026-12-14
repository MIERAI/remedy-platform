package main

// Verifier sanity (design §11.1「确认器的自检」): the verifier itself can be wrong — a symptom-only check passed a CPU
// fix while the memory crash loop went on. So, per scenario of a live run, over the run's TSDB copy: the resolved
// conditions of every incident whose root fix went live (verify query, triggering alert stopped, workload health)
// must FAIL just before the fix went live (the no-op: the fault, untouched) and must HOLD when the verifier decided
// resolved. A fix that passes at the no-op instant means the check cannot tell fixed from not fixed.
//
// Usage: zoo-runner -verify-sanity <run dir> -tsdb <id> [-replay-dir …] — writes <run dir>/verify-sanity.md.

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/server"
	"github.com/MIERAI/remedy-platform/internal/source/prometheus"
	"github.com/MIERAI/remedy-platform/internal/verify"
	"github.com/MIERAI/remedy-platform/internal/verifycheck"
)

// SanityRow: one incident's check.
type SanityRow struct {
	Scenario, Incident, Op, Outcome string
	FixMatches                      bool // the platform's fix was the scenario's reference fix
	NoopFails, FixHolds             *bool
	NoopNote, FixNote               string
}

func verifySanity(ctx context.Context, runDir, replayDir, tsdbID string) ([]SanityRow, error) {
	b, err := os.ReadFile(filepath.Join(runDir, "results.json"))
	if err != nil {
		return nil, err
	}
	var res struct {
		Results []struct {
			ID         string `json:"id"`
			FixMatches bool   `json:"fix_matches"`
		} `json:"results"`
	}
	if err := json.Unmarshal(b, &res); err != nil {
		return nil, err
	}
	rp := &replayer{replayDir: replayDir, label: "sanity", proms: map[string]string{}}
	defer rp.stop()
	base, err := rp.prom(ctx, tsdbID)
	if err != nil {
		return nil, err
	}
	u, _ := url.Parse(base)
	proxy := httputil.NewSingleHostReverseProxy(u)
	srvURL, stop := serveLocal(proxy)
	defer stop()
	src := prometheus.New("prometheus", srvURL)
	v := &verify.Verifier{Sources: server.Sources{"prometheus": src}, Trigger: true, Health: &verifycheck.Health{}}
	var rows []SanityRow
	for _, sc := range res.Results {
		ib, err := os.ReadFile(filepath.Join(runDir, sc.ID, "incidents.json"))
		if err != nil {
			continue
		}
		var incs []port.Incident
		if json.Unmarshal(ib, &incs) != nil {
			continue
		}
		for _, inc := range incs {
			if inc.Proposal == nil || inc.Proposal.Verify == nil || inc.Proposal.Track == contract.TrackMitigation || inc.LiveAt == nil {
				continue
			}
			row := SanityRow{Scenario: sc.ID, Incident: inc.ID, Op: inc.Proposal.Change.Plugin + "/" + inc.Proposal.Change.Op, FixMatches: sc.FixMatches}
			if inc.Outcome != nil {
				row.Outcome = inc.Outcome.State
			}
			// the no-op instant: just before the fix went live, but not before the incident existed (its alert may still
			// have been pending 30s earlier: a check that "holds" then says nothing)
			noop := inc.LiveAt.Add(-30 * time.Second)
			if inc.CreatedAt.After(noop) && !inc.CreatedAt.After(*inc.LiveAt) {
				noop = inc.CreatedAt
			}
			if c, err := v.ConditionsAt(ctx, inc, noop); err == nil {
				f := !c.All()
				row.NoopFails, row.NoopNote = &f, c.Note
			} else {
				row.NoopNote = err.Error()
			}
			if o := inc.Outcome; o != nil && o.State == contract.OutcomeResolved {
				if c, err := v.ConditionsAt(ctx, inc, o.At); err == nil {
					h := c.All()
					row.FixHolds, row.FixNote = &h, c.Note
				} else {
					row.FixNote = err.Error()
				}
			}
			rows = append(rows, row)
		}
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].Scenario < rows[j].Scenario })
	return rows, nil
}

func sanityMarkdown(rows []SanityRow) string {
	mark := func(b *bool) string {
		switch {
		case b == nil:
			return "—"
		case *b:
			return "✅"
		}
		return "❌"
	}
	var sb strings.Builder
	sb.WriteString("# verifier sanity\n\nno-op = the resolved conditions just before the fix went live (must fail); fix = at the verifier's resolved decision (must hold).\n\n")
	sb.WriteString("| scenario | incident | op | reference fix | outcome | no-op fails | fix holds | notes |\n|---|---|---|---|---|---|---|---|\n")
	for _, r := range rows {
		fmt.Fprintf(&sb, "| %s | %s | %s | %v | %s | %s | %s | %s |\n", r.Scenario, r.Incident, r.Op, r.FixMatches, r.Outcome,
			mark(r.NoopFails), mark(r.FixHolds), strings.ReplaceAll(strings.TrimSpace(r.NoopNote+" / "+r.FixNote), "|", "/"))
	}
	return sb.String()
}

// serveLocal: an HTTP server on a free local port.
func serveLocal(h http.Handler) (string, func()) {
	ln, err := listenLocal()
	if err != nil {
		return "", func() {}
	}
	s := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = s.Serve(ln) }()
	return "http://" + ln.Addr().String(), func() { _ = s.Close() }
}

func listenLocal() (net.Listener, error) { return net.Listen("tcp", "127.0.0.1:0") }
