package runbook

import (
	"fmt"
	"regexp"
)

// DefaultDir: where runbooks go inside the target repository.
const DefaultDir = "docs/runbooks"

// Route: where the runbooks of one application go. The default target is the described workload's own
// repository (its docs/runbooks/), never the platform's or another product's repository: a runbook describes
// the user's system, so it lives and is kept fresh next to that system.
type Route struct {
	App  string `yaml:"app"`  // anchored regexp over Signature.App (namespace without the environment suffix)
	Repo string `yaml:"repo"` // owner/name (GitHub)
	Dir  string `yaml:"dir"`  // directory in that repo; "" = the config's dir, else DefaultDir
}

// Routing: the `runbook:` section of remedy.yaml.
//
//	runbook:
//	  dir: docs/runbooks                         # default for every route
//	  repos:                                     # first match wins
//	    - {app: storefront, repo: owner/storefront}
//	    - {app: "shop-.*", repo: owner/shop, dir: ops/runbooks}
type Routing struct {
	Dir   string  `yaml:"dir"`
	Repos []Route `yaml:"repos"`
}

// Check validates the routes.
func (r Routing) Check() error {
	for i, x := range r.Repos {
		if x.App == "" || x.Repo == "" {
			return fmt.Errorf("runbook.repos[%d]: app and repo are required", i)
		}
		if _, err := regexp.Compile("^(?:" + x.App + ")$"); err != nil {
			return fmt.Errorf("runbook.repos[%d].app: %w", i, err)
		}
	}
	return nil
}

// Target: the repository and directory for a signature. override (--repo) wins for every signature; ok is
// false when nothing names a repository for this application.
func (r Routing) Target(s Signature, overrideRepo, overrideDir string) (repo, dir string, ok bool) {
	dir = firstNonEmpty(overrideDir, r.Dir, DefaultDir)
	if overrideRepo != "" {
		return overrideRepo, dir, true
	}
	for _, x := range r.Repos {
		if regexp.MustCompile("^(?:" + x.App + ")$").MatchString(s.App) {
			return x.Repo, firstNonEmpty(overrideDir, x.Dir, r.Dir, DefaultDir), true
		}
	}
	return "", "", false
}

func firstNonEmpty(xs ...string) string {
	for _, x := range xs {
		if x != "" {
			return x
		}
	}
	return ""
}
