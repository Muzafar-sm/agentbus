package harness_test

import (
	"testing"

	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/redact"
)

// The line that signs an agent's home in is copied from an error and run, and every
// error is redacted: none of it is hidden, for any harness.
func TestTheHomeSignInLineIsShownWhole(t *testing.T) {
	for _, h := range harness.All() {
		line := harness.HomeLoginLine(h.Info(), "/Users/me/.local/share/agentbus-runner/homes/a_0123456789abcdef")
		if got := redact.String("To sign it in, run this on box as you: " + line); got != "To sign it in, run this on box as you: "+line {
			t.Errorf("%s: %s", h.Info().Name, got)
		}
	}
}
