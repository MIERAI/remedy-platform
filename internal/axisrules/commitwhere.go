package axisrules

import (
	"sort"

	"github.com/MIERAI/remedy-platform/internal/decide"
)

// WhereOfCommit: the place the repository commit's changed fields point to — for a conclusion whose category names
// no place of its own (config_regression: "a configuration change deployed through the repository"), the way the
// drift items give a config_drift conclusion its place. A changed field points to a place when that place's fix
// surface (under the facts' switches: Fixes.Origin widens the scheduling place) is the only one that has it
// (schedulingGates, imagePullPolicy; not resources, env or pod annotations, which several places have, and not a whole
// container or a cut / object-level change, which fit every place). The place is the one such a field points to; ""
// when the commit's fields are not known, the commit also changed another object (CommitOthers), or no field or
// fields of two places point anywhere. "" leaves the conclusion without a place, as before: no revert is decided for
// it. Whether the revert then undoes more than the cause is the decision's (action_policy.revert_only_cause).
func (f Facts) WhereOfCommit() decide.Where {
	if len(f.CommitPaths) == 0 || len(f.CommitOthers) > 0 {
		return ""
	}
	places := make([]string, 0, len(fixSurface))
	for w := range fixSurface {
		places = append(places, string(w))
	}
	sort.Strings(places)
	var found decide.Where
	for _, path := range f.CommitPaths {
		var fits []decide.Where
		for _, p := range places {
			if surface, ok := f.surface(decide.Where(p)); ok && pathFits(path, surface) {
				fits = append(fits, decide.Where(p))
			}
		}
		if len(fits) != 1 {
			continue // several places (or none) have this field: it does not say which
		}
		if found != "" && found != fits[0] {
			return "" // fields of two places
		}
		found = fits[0]
	}
	return found
}
