package kubestate

import (
	"fmt"
	"regexp"
	"sort"
	"time"
)

// Env values changed live (2026-12-09). The value comparison (drift.go) does not compare env, and the out-of-band
// check (drift_owned.go) skips fields the repository declares, so `kubectl set env deploy/worker WORK_TIME=45s` on a
// variable the repository declares was invisible: the worker slowed down and the diagnosis had no fact pointing at it.
// EnvChanges lists declared literal env values (value:, not valueFrom:) whose live value differs. In the default action
// policy tier it is evidence for the diagnosis only — it is not drift: no resync is derived from it (the drift label
// and PlatformFix stay as they are, so the action does not change with this fact). Only a provider with
// EnvValueDrift (the lab tier, drift_env_lab.go) counts it as drift.
//
// Values are evidence too, but an env value can be a secret: a value is shown only when it looks harmless (a number,
// a duration, a size, true / false); otherwise the line says that it differs and does not show it.

// EnvChange: one declared env variable whose live value differs.
type EnvChange struct {
	Kind, Name, Container, Var string
	Live, Desired              string // shown values, or "" when not shown
	Shown                      bool
	Unset                      bool // declared, but not set live at all
	Ref                        bool // the live value is a reference (valueFrom): never compared as a value, never drift
	ChangedAt                  time.Time
	Recent                     bool
}

var harmlessValue = regexp.MustCompile(`^(?i:-?[0-9]+(\.[0-9]+)?(ns|us|µs|ms|s|m|h|d|k|ki|m|mi|g|gi|%)?|true|false|yes|no|on|off)$`)

// Line: the fact for the diagnoser.
func (e EnvChange) Line() string {
	what := "value differs from the repository (value not shown)"
	switch {
	case e.Unset:
		what = "declared in the repository but not set live"
	case e.Shown:
		what = fmt.Sprintf("= %s live (repository: %s)", e.Live, e.Desired)
	}
	when := ""
	if !e.ChangedAt.IsZero() {
		when = fmt.Sprintf(", object last written %s", e.ChangedAt.UTC().Format(time.RFC3339))
	}
	return fmt.Sprintf("Env changed live: %s %s container %s env %s %s%s", e.Kind, e.Name, e.Container, e.Var, what, when)
}

// EnvChanges compares the declared literal env values of the desired workloads with the live ones.
func (s *Snapshot) EnvChanges(desired []map[string]any, since time.Time) []EnvChange {
	var out []EnvChange
	for _, o := range desired {
		kind, _ := o["kind"].(string)
		if kind != "Deployment" && kind != "StatefulSet" {
			continue
		}
		name, _ := mapOf(o["metadata"])["name"].(string)
		var live *Workload
		for i := range s.Workloads {
			if s.Workloads[i].Kind == kind && s.Workloads[i].Metadata.Name == name {
				live = &s.Workloads[i]
			}
		}
		if live == nil {
			continue // a missing workload is the drift check's
		}
		changed := live.Metadata.changedAt()
		pod := mapOf(mapOf(mapOf(o["spec"])["template"])["spec"])
		cs, _ := pod["containers"].([]any)
		for _, c := range cs {
			dc := mapOf(c)
			cname, _ := dc["name"].(string)
			var lc *container
			for i := range live.Spec.Template.Spec.Containers {
				if live.Spec.Template.Spec.Containers[i].Name == cname {
					lc = &live.Spec.Template.Spec.Containers[i]
				}
			}
			if lc == nil {
				continue
			}
			envs, _ := dc["env"].([]any)
			for _, ev := range envs {
				de := mapOf(ev)
				v, _ := de["name"].(string)
				want, literal := de["value"]
				if v == "" || !literal || de["valueFrom"] != nil {
					continue // only literal values are compared
				}
				w := fmt.Sprint(want)
				found, ref, got := false, false, ""
				for _, le := range lc.Env {
					if le.Name == v {
						found = true
						if len(le.ValueFrom) > 0 && string(le.ValueFrom) != "null" {
							ref, got = true, "\x00valueFrom" // replaced by a reference: differs
						} else {
							got = le.Value
						}
					}
				}
				if found && got == w {
					continue
				}
				e := EnvChange{Kind: kind, Name: name, Container: cname, Var: v, Unset: !found, Ref: ref, ChangedAt: changed, Recent: changed.After(since)}
				if found && harmlessValue.MatchString(w) && harmlessValue.MatchString(got) {
					e.Live, e.Desired, e.Shown = got, w, true
				}
				out = append(out, e)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		return a.Kind+"/"+a.Name+"/"+a.Container+"/"+a.Var < b.Kind+"/"+b.Name+"/"+b.Container+"/"+b.Var
	})
	return out
}

// RecentEnvChanges: env changes of objects written after Since.
func (f Facts) RecentEnvChanges() []EnvChange {
	var out []EnvChange
	for _, e := range f.EnvChanges {
		if e.Recent {
			out = append(out, e)
		}
	}
	return out
}
