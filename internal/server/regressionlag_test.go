package server

import (
	"strings"
	"testing"
	"time"

	"github.com/MIERAI/remedy-platform/internal/verifycheck"
)

// verify.regression_lag_aware: off (absent or false) = the zero watch, as before; on with the default or a set lag; a
// lag without the switch, or a negative one, is refused.
func TestRegressionLagAwareConfig(t *testing.T) {
	for _, body := range []string{labBase, labBase + "verify: {regression_lag_aware: false}\n"} {
		c, err := loadYAML(t, body)
		if err != nil {
			t.Fatal(err)
		}
		if c.Verify.regressionWatch() != (verifycheck.Regression{}) {
			t.Errorf("off: %+v", c.Verify.regressionWatch())
		}
	}
	c, err := loadYAML(t, labBase+"verify: {regression_lag_aware: true}\n")
	if err != nil || c.Verify.regressionWatch() != (verifycheck.Regression{LagAware: true}) {
		t.Fatalf("on: %v %+v", err, c)
	}
	c, err = loadYAML(t, labBase+"verify: {regression_lag_aware: true, regression_lag: 8m}\n")
	if err != nil || c.Verify.regressionWatch() != (verifycheck.Regression{LagAware: true, Lag: 8 * time.Minute}) {
		t.Fatalf("lag: %v", err)
	}
	for _, bad := range []string{"verify: {regression_lag: 8m}\n", "verify: {regression_lag_aware: true, regression_lag: -1m}\n"} {
		if _, err := loadYAML(t, labBase+bad); err == nil || !strings.Contains(err.Error(), "regression_lag") {
			t.Errorf("%q: %v", bad, err)
		}
	}
}
