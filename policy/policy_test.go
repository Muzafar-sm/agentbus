package policy

import (
	"testing"
)

// Sandbox, stored by a release before 0.7.4, reads as Copy: an agent or a job
// that names it is one of Copy's. No other word changes.
func TestStoredSandboxIsCopy(t *testing.T) {
	if m := StoredMode("sandbox"); m != Copy {
		t.Errorf("sandbox is %q, want %q", m, Copy)
	}
	for _, m := range []string{Direct, Copy, "", "Sandbox", "admin"} {
		if StoredMode(m) != m {
			t.Errorf("%q reads as %q", m, StoredMode(m))
		}
	}
}
