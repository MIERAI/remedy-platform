package server

// Two hooks around an incident's life (design §6.9 / §6.10), both optional:
//
//   - regression capture: when an incident is diagnosed its symptom is snapshotted, when it closes it becomes a
//     replay fixture labeled only from a trustworthy source (internal/regress);
//   - horizontal scan: when a root fix is verified (resolved), the other workloads in its scope are checked for the
//     same latent defect (internal/scan). Report-only by default; in a lab (lab: true, mode pr) a finding with a
//     mechanical fix may become an incident of its own, diagnosed by the scan's rule, and go through the normal
//     propose path (L-level scope, fix templates, consistency, op precision, the PR budget, rejection memory).

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
	"github.com/MIERAI/remedy-platform/internal/scan"
)

// SourceHorizontalScan: the symptom source of incidents the horizontal scan opens.
const SourceHorizontalScan = "horizontal-scan"

// Regress: the regression capture hook (regress.Capturer).
type Regress interface {
	Begin(ctx context.Context, incident string, s contract.Symptom, at time.Time) error
	Finish(ctx context.Context, inc port.Incident) (string, error)
}

// Horizontal: the horizontal scan hook.
type Horizontal struct {
	Scanner interface {
		Scan(ctx context.Context, t scan.Trigger, busy map[string]string) (scan.Report, error)
	}
	Reports string // directory for scan-<incident>.md / .json
	// OpenPRs: a finding with a fix becomes an incident that may get a PR (lab only, config check).
	OpenPRs bool
}

// openStates: an incident in one of these is still being worked on.
var openStates = []string{StateOpen, StateDiagnosing, StateDiagnosed, StateProposed, StatePROpen, StateMerged, StateVerifying, StateNoFix}

// closedForCapture: outcomes that end an incident (a not-effective fix or a mitigation goes on).
func closedForCapture(o contract.Outcome) bool {
	if o.Track == contract.TrackMitigation {
		return false
	}
	switch o.State {
	case contract.OutcomeResolved, contract.OutcomeReportOnly, contract.OutcomeNoFix, contract.OutcomeRejected:
		return true
	}
	return false
}

// capture: the closed incident's fixture.
func (s *Server) capture(ctx context.Context, r *Report, o contract.Outcome) {
	if s.d.Regress == nil || !closedForCapture(o) {
		return
	}
	inc, err := s.d.Store.GetIncident(ctx, o.Incident)
	if err != nil || inc == nil {
		r.fail(fmt.Errorf("regression %s: %v", o.Incident, err))
		return
	}
	if inc.Diagnosis == nil || inc.Symptom.Source == SourceHorizontalScan {
		return // nothing was diagnosed; the scan's own incidents are no new cases
	}
	if inc.Outcome == nil {
		oc := o
		inc.Outcome = &oc
	}
	p, err := s.d.Regress.Finish(ctx, *inc)
	if err != nil {
		r.fail(fmt.Errorf("regression %s: %w", o.Incident, err))
		return
	}
	r.Fixtures = append(r.Fixtures, p)
}

// horizontal: the scan after a verified root fix.
func (s *Server) horizontal(ctx context.Context, r *Report, inc port.Incident, now time.Time) {
	h := s.d.Horizontal
	p := inc.Proposal
	if h == nil || p == nil || p.Track == contract.TrackMitigation || inc.Symptom.Source == SourceHorizontalScan {
		return
	}
	t := scan.Trigger{Incident: inc.ID, Category: p.Category, Change: p.Change, Target: p.Target, At: now}
	if len(scan.Classes(t.Category, t.Change)) == 0 {
		return
	}
	busy := map[string]string{}
	open, err := s.d.Store.ListByState(ctx, openStates...)
	if err != nil {
		r.fail(fmt.Errorf("scan %s: %w", inc.ID, err))
		return
	}
	for _, o := range open {
		if o.ID != inc.ID && o.Symptom.Target.Namespace != "" {
			busy[o.Symptom.Target.Namespace+"/"+o.Symptom.Target.Name] = o.ID
		}
	}
	rep, err := h.Scanner.Scan(ctx, t, busy)
	if err != nil {
		r.fail(fmt.Errorf("scan %s: %w", inc.ID, err))
		return
	}
	var opened []string
	if h.OpenPRs {
		for _, f := range rep.Findings {
			if id, err := s.openFinding(ctx, inc, t, f, now); err != nil {
				r.fail(fmt.Errorf("scan %s: %w", inc.ID, err))
			} else if id != "" {
				opened = append(opened, id)
				r.Opened = append(r.Opened, id)
			}
		}
	}
	md := rep.Markdown()
	if len(opened) > 0 {
		md += "\n实验环境(open_prs): 这些发现开成了事件, 走正常的提案路径(闸门照旧): " + strings.Join(opened, ", ") + "\n"
	} else if len(rep.Findings) > 0 {
		md += "\n只出报告(horizontal_scan.open_prs 没开, 或者没有机械的修法 / 已有事件在处理)。\n"
	}
	dir := h.Reports
	if err := os.MkdirAll(dir, 0o755); err != nil {
		r.fail(fmt.Errorf("scan report: %w", err))
		return
	}
	path := filepath.Join(dir, "scan-"+inc.ID+".md")
	if err := os.WriteFile(path, []byte(md), 0o644); err != nil {
		r.fail(fmt.Errorf("scan report: %w", err))
		return
	}
	if b, err := json.MarshalIndent(rep, "", "  "); err == nil {
		_ = os.WriteFile(filepath.Join(dir, "scan-"+inc.ID+".json"), b, 0o644)
	}
	r.Scans = append(r.Scans, path)
	s.d.Log.Info("horizontal scan", "incident", inc.ID, "findings", len(rep.Findings), "clean", len(rep.Clean), "opened", len(opened), "report", path)
}

// openFinding: a finding with a fix → an incident in state diagnosed, diagnosed by the scan's rule (its evidence
// as claims, re-checked by construction: manifest facts and the scan's own queries). "" = not opened (no fix,
// handled by another incident, already open).
func (s *Server) openFinding(ctx context.Context, from port.Incident, t scan.Trigger, f scan.Finding, now time.Time) (string, error) {
	if f.Fix == nil || f.Handled != "" {
		return "", nil
	}
	layer, ok := ai.LayerOf(f.Category)
	if !ok {
		return "", fmt.Errorf("finding category %s is not in the vocabulary", f.Category)
	}
	key := strings.Join([]string{f.Class, f.Namespace, f.Workload, f.Container}, "/")
	sy := contract.Symptom{Schema: contract.SchemaSymptom, ID: "scan-" + from.ID + "-" + strings.ReplaceAll(key, "/", "-"),
		Fingerprint: SourceHorizontalScan + "/" + key, Kind: "custom", Source: SourceHorizontalScan, StartsAt: now,
		Target:  contract.Target{Kind: "k8s-workload", Namespace: f.Namespace, Name: f.Workload, Repo: t.Target.Repo},
		Summary: fmt.Sprintf("横向扫描(%s 修好之后): %s", from.ID, f.Summary),
		Labels:  map[string]string{"remedy_scan_from": from.ID, "remedy_scan_checks": strings.Join(f.Checks, ","), "namespace": f.Namespace}}
	if ex, err := s.d.Store.FindOpenByFingerprint(ctx, sy.Fingerprint); err != nil || ex != nil {
		return "", err
	}
	var claims []contract.Claim
	for _, e := range f.Evidence {
		claims = append(claims, contract.Claim{Evidence: e, Rechecked: true})
	}
	d := contract.Diagnosis{Schema: contract.SchemaDiagnosis, ID: "diag-" + sy.ID, Symptom: sy.ID, By: "rule", Rule: "horizontal-scan/" + f.Class,
		Hypotheses: []contract.Hypothesis{{Statement: f.Summary, Claims: claims, Accepted: true}},
		Conclusion: &contract.Conclusion{Category: f.Category, Layer: layer,
			Cause: fmt.Sprintf("和 %s/%s 已确认修好的问题(%s)相同的缺陷: %s", t.Target.Namespace, t.Target.Name, t.Incident, f.Summary)},
		Fix: f.Fix, At: now}
	inc := port.Incident{ID: incidentID(sy), Symptom: sy, State: StateDiagnosed, Diagnosis: &d, CreatedAt: now, UpdatedAt: now}
	if err := s.d.Store.PutIncident(ctx, inc); err != nil {
		return "", err
	}
	return inc.ID, nil
}
