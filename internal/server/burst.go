package server

import (
	"context"
	"fmt"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"
)

// Burst scan (design §6.18): a burst of service-level incidents in a namespace with no root candidate among the open
// incidents — the faulted workload raised no alert of its own (a database that only throttles). One platform-side
// scan of the namespace's workloads for resource saturation (context/saturation); each saturated workload becomes a
// synthetic root-candidate incident (kind resource-saturation, source platform-scan) with the signals as evidence,
// ordered and holding like any root. It lives while the scan still finds the saturation (re-checked on each intake)
// and is resolved when it stops.

const (
	// KindSaturation: a synthetic incident of the burst scan (a root candidate).
	KindSaturation = "resource-saturation"
	// SourcePlatformScan: the symptom source of synthetic incidents.
	SourcePlatformScan = "platform-scan"
	// AnnotationSaturation: the scan's evidence (AI document "saturation").
	AnnotationSaturation = "remedy.saturation"
	// LabelSaturation: the signals that crossed thresholds, "+"-joined.
	LabelSaturation = "remedy_saturation"

	defaultBurstN = 3
)

func (s *Server) burstN() int {
	if s.o.Cascade.BurstN > 0 {
		return s.o.Cascade.BurstN
	}
	return defaultBurstN
}

func (s *Server) burstWindow() time.Duration {
	if s.o.Cascade.Window > 0 {
		return s.o.Cascade.Window
	}
	return defaultCascadeWindow
}

// burstScan runs after intake: scans namespaces with a burst and no root, and re-checks open synthetic incidents.
// Their fingerprints are added to sc.active while the saturation holds.
func (s *Server) burstScan(ctx context.Context, r *Report, now time.Time, sc *alertScan) error {
	if s.d.Saturation == nil {
		return nil
	}
	incs, err := s.d.Store.ListByState(ctx, s.openRootStates()...)
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	type nsInfo struct {
		burst     int
		earliest  time.Time
		root      bool
		synthetic bool
	}
	nss := map[string]*nsInfo{}
	win := s.burstWindow()
	for _, inc := range incs {
		ns := inc.Symptom.Target.Namespace
		if ns == "" {
			continue
		}
		i := nss[ns]
		if i == nil {
			i = &nsInfo{}
			nss[ns] = i
		}
		switch {
		case inc.Symptom.Source == SourcePlatformScan:
			i.synthetic = true
		case rootCandidate(inc) && s.rootOpen(inc, *sc):
			i.root = true
		case holdable(inc) && now.Sub(inc.Symptom.StartsAt) <= win:
			i.burst++
			if i.earliest.IsZero() || inc.Symptom.StartsAt.Before(i.earliest) {
				i.earliest = inc.Symptom.StartsAt
			}
		}
	}
	for ns, i := range nss {
		scan := i.synthetic || (i.burst >= s.burstN() && !i.root)
		if !scan {
			continue
		}
		fs, err := s.d.Saturation.Scan(ctx, ns, now)
		if err != nil {
			r.fail(err)
			sc.complete = false // a synthetic incident's state is unknown this time: nothing is cleared
			continue
		}
		for _, f := range fs {
			fp := "saturation/" + ns + "/" + f.Workload
			sc.active[fp] = true
			if i.burst < s.burstN() || i.root {
				continue // re-check only: keeps existing synthetic incidents alive, opens none
			}
			existing, err := s.d.Store.FindOpenByFingerprint(ctx, fp)
			if err != nil {
				return fmt.Errorf("store: %w", err)
			}
			if existing != nil {
				continue
			}
			sy := contract.Symptom{Schema: contract.SchemaSymptom, ID: fp + "/" + now.UTC().Format("20060102T1504"), Fingerprint: fp,
				Kind: KindSaturation, Source: SourcePlatformScan, StartsAt: i.earliest,
				Summary: fmt.Sprintf("platform scan: %s/%s saturated (%s) during a burst of %d incidents", ns, f.Workload, f.Names(), i.burst),
				Target:  contract.Target{Kind: "k8s-workload", Namespace: ns, Name: f.Workload, Labels: map[string]string{LabelSaturation: f.Names()}},
				Labels:  map[string]string{"namespace": ns}, Annotations: map[string]string{AnnotationSaturation: f.Text()}}
			inc := port.Incident{ID: incidentID(sy), Symptom: sy, State: StateOpen, CreatedAt: now, UpdatedAt: now}
			if err := s.d.Store.PutIncident(ctx, inc); err != nil {
				return fmt.Errorf("store: %w", err)
			}
			r.Opened = append(r.Opened, inc.ID)
			r.touch(inc)
		}
	}
	return nil
}
